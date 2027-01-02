# secrets-lib

A Helm **library chart** (`type: library`) that holds the one way a platform
chart declares its secrets: the namespace's External Secrets reader, the
values the chart owns, and the entrypoint shim for mounted files (SEC-200).

## Role in Catalyst

Control-plane plumbing, never a user surface. It renders nothing on its own:
a chart lists it as a file dependency and `helm dependency build` vendors it
into that chart's package, the way `platform/topology-lib` is used. It is not
published on its own (`blueprint-release.yaml` skips library charts). The
model it implements is the secrets design of [`docs/SECURITY.md`](../../docs/SECURITY.md)
and the bp-openbao layout in [`platform/openbao`](../openbao/README.md):
tier A values are synced Secrets under `openova/apps/<namespace>/`; tier B
values live only in OpenBao mount `mounted/` and reach a pod as a file.

```yaml
# Chart.yaml of a consumer
dependencies:
  - name: secrets-lib
    version: 0.1.0
    repository: "file://../../secrets-lib/chart"
```

## Templates

| Template | Input | Renders |
|---|---|---|
| `openova.secretStores` | the root context, or `dict "ctx" . "namespace" <name>` | ServiceAccount `eso-reader`, SecretStore `openbao` (mount `secret`, role `eso-ns`) |
| `openova.generatedSecrets` | `dict "ctx" . "secrets" .Values.generatedSecrets "peers" <list> "primary" <bool> "self" <region>` and optional `"namespace" <name>` and `"pushToPeers" <bool>` | per value, below |
| `openova.envFromFiles` | `dict "map" <var: file> "exec" <list>` | `command` and `args` of the shim |
| `openova.bus.secretProviderClass`, `.env`, `.volumeMount`, `.volume` (SEC-664) | `dict "account" <name in docs/contracts/C3-bus-accounts.yaml>`, the class also `"ctx" .` | the sign-in of a workload to the message bus: its password as a file, and the two variables that name the account and the file |
| `openova.dbBinder` (SEC-290) | `dict "ctx" . "cluster" <CNPG Cluster> "static" <list> "dynamic" <list>` and optional `"namespace" <name>` and `"regions" {name, self, primary, peers}` (SEC-291) | the database engine of OpenBao for that Cluster, below |
| `openova.dbCredentials` (SEC-291) | `dict "ctx" . "name" <SecretProviderClass> "serviceAccount" <sa> "database" <db> "mode" <static, ro or rw>` and optional `"regions"` | the SecretProviderClass of a consumer of the engine, below |

**`openova.dbBinder`** (SEC-290, variant C of spike SEC-280) — the one binder
of a database chart (bp-postgres, bp-wordpress-tenant). `static` entries are
`{serviceAccount, database, role, setRole}`: a role the Cluster declares in
`managed.roles` with login and no `passwordSecret`, whose password OpenBao
sets; the pods of `serviceAccount` read user name and password at
`db/static-creds/<ns>.<serviceAccount>.<database>`; `setRole` (optional) is
the role its sessions take at login. `dynamic` entries are `{serviceAccount,
database, mode, ttl}` (mode `ro` or `rw`, ttl default 1h, at most 24h): a read
of `db/creds/<ns>.<serviceAccount>.<database>.<mode>` makes a user that is a
member of group role `<database>_<mode>` and takes that role at login.
It renders ConfigMap `<cluster>-openbao-db-roles` (one key per OpenBao role,
its JSON object: the work list, readable by any other controller), the
binder's identity `<release>-openbao-db-binder` (ServiceAccount, and Role and
RoleBinding with get and list on pods and create on `pods/exec`), the network
rule `<cluster>-openbao-db-engine` (a CiliumNetworkPolicy, where the cluster
has that API: the server pods of OpenBao, in `openova.secrets.openbaoNamespace`,
default `openbao`, reach this Cluster's instances on 5432; it only adds and
starts no default deny, so no calling chart has to open that flow) and Job
`openbao-db-bind-<hash>`, whose name carries a hash of every input. A
prerequisite that is not there yet ends the run, and kubelet starts it again
in the same pod after its growing pause (at most 5 minutes) until it succeeds.
The Job runs psql as the superuser inside the Cluster's primary instance (local
socket: no Secret holds a superuser password), makes the management role
`openbao_dbadmin` outside `managed.roles` with a new random password and only
the ADMIN OPTION (INHERIT FALSE, SET FALSE) on the group roles and the static
roles (and `pg_signal_backend`), then writes the connection
`db/config/<ns>.<cluster>` (that password, written nowhere else), the static
and the dynamic roles, logged in to OpenBao as role `db-binder`. A dynamic
user's revocation ends its sessions and drops it (`DROP ROLE IF EXISTS`
only). Refused: a cluster, service account, database or role name outside
its grammar, a reserved or `pg_` role, a mode other than `ro` and `rw`, a ttl
over 24h, one OpenBao or database role named twice, a static role that is a
group role, a static role over 61 characters or named like another entry's
second login, and lists that are not lists.

**A change of a password refuses nobody** (SOV-664;
`templates/_db-rotator.tpl`, CronJob `openbao-db-rotate-<hash>`, in one region
too). Two logins take turns: beside the entry's role the rotator makes
`<role>_b`, a member of it whose sessions take the same role. A change sets a
new password on the login that is NOT in use and points the OpenBao role at
it; the login in use stays as it is until every Pod has the new one. It stays
valid for 24 hours after its last session at least, then it is retired
(its password is removed) and waits for its next turn. The one rule: no password
is ever set on a login that a mounted copy names, in this region or in another.
A shorter poll of the secret store instead would only shorten the time in which
a login is refused, never end it.

- *When:* every 30 days, and once for each new word in
  `openova.secrets.dbPasswordChange` (kit key `DB_PASSWORD_CHANGE`, which the
  owner of a Sovereign sets with `PUT /api/v1/sovereign/kit-keys/{key}`; a date
  is a good word). Nobody else changes it: `db/rotate-role` called by hand
  changes the login in use, and refuses it until the Pods have the new one.
- *What a consumer does:* it reads BOTH files, `username` and `password`. A
  workload whose SecretProviderClass does not take the user name holds every
  change back: the status says `reader-fixed-login` and names the class.
- *Where it stands:* ConfigMap `<name>-openbao-db-rotation`, one line per role,
  `<state> <unix time> <sentence>`. `current`, `rotated` and `taken-over` are
  the good ends; `waiting...`, `settling` and `copy-pending` say what a change
  waits for; `former-login-in-use` names who still holds the former login;
  `change-unfinished` is a change that was begun and not ended, by a store that
  was away, a run that was cut or a primary that moved: the next run in the
  region that is primary then ends it, and until it has the line stays.
- *Two regions with two different logins* (a change cut between two stores): a
  third login, `<role>_c`, takes over from both.

**Across regions** (`regions` with a peer, SEC-291, spike SEC-280 points 6
and 7; `templates/_db-regions.tpl`) one OpenBao rotates each static role at a
time, the one of the region where the database is primary (`primary`, from
the caller's single source: `openova.topology` or the instance's own side and
failover values). Every region renders its view of the primary (a Fake
generator and PushSecret `<name>-db-region-view` into the region's own store,
`vault-region1` or in an Organization the SecretStore `openbao`, and into
`vault-<peer>`) and the rotator CronJob `openbao-db-rotate-<hash>`; only the
primary region renders the binder Job (no static role: the rotator writes
them), the copy of each static role (a VaultDynamicSecret generator reading
`db/static-creds/<role>` and PushSecret `<name>-db-copy-<hash>`, every
minute, into both stores) and the reaper CronJob `openbao-db-reap-<hash>`.
The rotator takes a role over (one change) only when its region's view and
every peer's view name its region and have for 900 s (so the former owner's
copy writer is gone), deletes it from a store that does not own
it, starts no change while a copy is behind or a region has not reported
that its readers take the user name (Fake generator and PushSecret
`<name>-db-region-readers`), and writes each decision into ConfigMap
`<name>-openbao-db-rotation`. The reaper drops a user of the
engine's name form `dbe-<mark>-...` issued by another region's store whose
validity passed and that owns nothing. A dynamic user is issued in the
primary region only.

**The copy, the contract a consumer reads** — key
`openova/apps/<database namespace>/db.static/<consumer namespace>/<service
account>/<database>` of the kv mount `secret` of every region's store, fields
`username` and `password`, written by External Secrets of the primary region
only (its PushSecret, from the static role of that region's store);
`openova.dbCredentials` mounts them as the files `username` and `password` at
the same path in every region (policy `workload` of bp-openbao reads it for the
pod's own namespace and service account). From a change until a pod's files
show it: 60 s for the copy and 3600 s for the CSI driver's poll, 3660 s at
worst; until then the former user name and password stay valid.
A consumer reads the files for each new connection, or Reloader replaces its
Pods when the files change; `tools/guards/cmd/db-login-follows` holds a row for
each. A static role deleted and written again has a new password, so the
rotator deletes one only when another region is the primary: while the regions'
views disagree (a second region just switched on has written none yet) the role
stays, with its password.
External Secrets reads the static role as a ServiceAccount of the database's
namespace: for a consumer of another namespace the binder renders it, for a
consumer of the database's own namespace it is the consumer's own. That one
must be a lasting object of a release, never a Helm hook: while it is absent
the copy's PushSecret is not Ready (`could not get source secret`) and the
rotator does not rotate that role.

**`namespace`** (SEC-217) — the namespace of every value and of every object
the template renders for it: the Password, PushSecret and ExternalSecret,
the birth Job, its ServiceAccount `<release>-secrets-birth` and plan ConfigMap, the
paths `mounted/<ns>/...` and `openova/apps/<ns>/...`, and the peer roles
`secrets-birth-<ns>` and `openbao-peer-birth-<ns>`. Absent or null: the
release's namespace. A chart whose reader runs in another namespace names
it here; the birth Job then runs there, because OpenBao lets a birth Job
create only below its own namespace (`mounted/data/<ns>/*`). Give the same
`namespace` to `openova.secretStores` for a synced value. The namespace must
exist, and the release must be allowed to write there.

**`pushToPeers`** (SEC-341) — `true` or `false` (default `false`, also when
absent or null): no Job of this call logs in at a peer. It is for a chart of
the kit's foundation ring, installed before the regions are joined: a peer's
OpenBao is reached over the cluster mesh alone, which is connected after the
primary's kit is Ready, so a birth or seed Job of such a chart that logs in at
a peer fails every attempt on a fresh install. In the primary of several
regions every plan line then reaches this region only (`self`), and a shared
seeded synced value reaches each peer by a PushSecret from its own Secret
(below); a shared mounted value, which no Secret holds, stays in the
primary's store. A region that is not the primary renders as without it: the
ExternalSecrets of the shared synced values, and for each `mountedCopies`
entry a birth Job that only copies (no deadline, below). `false` renders byte
for byte as before.

```yaml
generatedSecrets:
  db-password:
    delivery: mounted        # mounted (tier B) | synced (tier A)
    epoch: 1                 # raising it rotates
    length: 32               # default 32
    symbols: 0               # default 0
    scope: sa                # sa | shared (mounted only)
    serviceAccount: wordpress
    sharedAcrossRegions: true   # default true
  model-credential:
    delivery: mounted
    epoch: 1
    serviceAccount: axon
    sharedAcrossRegions: false
    key: document            # mounted only; default password
    placeholder: true        # mounted only; default false
  master-key:
    delivery: mounted
    epoch: 1
    serviceAccount: chargeback
    length: 43
    seedFrom: {name: chargeback-master-key, key: master-key}   # mounted, or synced (SEC-254)
  api-key:
    delivery: synced
    registerId: <register entry>
    epoch: 1
    mountedCopies:
      - serviceAccount: organization-controller
```

- **mounted** — no Secret, ExternalSecret or PushSecret. The birth Job
  (`<release>-secrets-birth-<hash of the plan>`, service account `<release>-secrets-birth`,
  found by the labels `secrets.openova.io/library=secrets-lib` and
  `app.kubernetes.io/instance=<release>`,
  OpenBao role `secrets-birth`) writes the value at
  `mounted/<ns>/sa/<sa>/<name>/e<epoch>` or `mounted/<ns>/shared/<name>/e<epoch>`
  with create-only rights. A shared value is written by the primary region's
  Job into **every** region's OpenBao: its own first, then each peer through
  bp-openbao's peer trust (identity role `openbao-peer-birth-<ns>` here, role
  `secrets-birth-<ns>` on the peer's `jwt-peer-<self>` mount, create-only on
  `mounted/data/<ns>/*`). The Job reads the two roles from `PEER_OIDC_ROLE`
  and `PEER_ROLE`: every variable of the Job is a plain value, so no name
  holds a word the policy `secret-not-in-env` refuses (`PASSWORD`, `TOKEN`,
  `KEY`, `SECRET`; SEC-256). A region that is not the primary renders nothing for
  a shared value. A second run writes nothing: a value that exists here is
  read as present from its metadata, and a peer's refusal of the write while
  the token holds `create` is read as present.
- **mounted, `for`** (SEC-664) — `{namespace, serviceAccount}` of the one other
  workload that reads the value: a server makes one value per client. It lies at
  `mounted/<ns>/sa/<sa>/for/<its namespace>/<its service account>/<name>/e<epoch>`.
  The server reads it with its own right to `sa/<sa>/*`, the client with the
  line `mounted/data/+/sa/+/for/<its namespace>/<its service account>/*` of
  policy `workload` (bp-openbao); no other workload reads it. Only for
  `scope: sa`.
- **mounted, `key`** — the document holds the value under that key
  (`[A-Za-z0-9][-._A-Za-z0-9]*`) instead of `password`. A value without `key`
  is written under `password`, as before.
- **mounted, `placeholder: true`** — the Job creates the document once,
  create-only, holding the key with an empty string (no `length` or
  `symbols`), so a CSI mount of the path succeeds before the real value
  exists. A later writer with update rights replaces it; the Job reads the
  path as present and never writes it again. Raising the epoch creates a new
  empty placeholder at the new path.
- **mounted, `seedFrom`** (SEC-226) — `name` and `key` of a Secret of the
  value's namespace that holds the value today. When the store's path is
  absent the Job writes that key's value; only when the Secret does not exist
  (404) a new random value of `length` and `symbols`; a value the store holds
  is never read against the Secret or replaced. A Secret without the key, an
  empty value, a value that is not printable ASCII and any other answer of the
  API (a 403 too) fail the run before anything is written (exit 1), never a
  random value. The Job reads as its ServiceAccount `<release>-secrets-birth`, with a
  projected token of the API's audience and the cluster CA
  (`kube-root-ca.crt`); Role `<release>-secrets-birth-seed` grants `get` on exactly the
  Secrets its plan names (`resourceNames`) and RoleBinding
  `<release>-secrets-birth-seed` binds it. The value passes only through pipes and the
  Job's memory directory: never an argument, the environment or the log. A
  plan without a seed renders none of this, and the same script. Raising the
  epoch of a seeded value writes the Secret's value again at the new path
  while that Secret exists: to rotate, drop `seedFrom` with the raise.
- **synced** — Password generator and PushSecret (`IfNotExists`) into
  SecretStore `openbao` at `openova/apps/<ns>/<name>/e<epoch>`; ExternalSecret
  `<name>` with the register id. A shared value with peers is generated into the
  primary's own store alone: a second PushSecret, `<name>-e<epoch>-peers`
  (`Replace`), sends the value of Secret `<name>` to ClusterSecretStore
  `vault-<peer>` per peer. One push with a generator source must not name two
  stores: External Secrets makes a new value at each attempt, so a store that
  was not reachable at the first attempt would get, and with `IfNotExists` keep,
  another value than the first. The push reads the Secret's key
  `password-e<epoch>`, so after an epoch raise it waits for the new value and
  never sends the old one; in every region the Secret holds the key `epoch`, for
  which the birth Job of a `mountedCopies` entry waits. No value joins such a
  value (the render fails). Each PushSecret has `deletionPolicy: None`:
  no finalizer, and the born value stays in the store when the PushSecret is
  deleted (an epoch raise, a roll back, the namespace deleted); a later roll
  forward finds it. With `Delete` the finalizer sends a DELETE on the data
  path, which policy `eso-ns` does not grant, so the PushSecret would stay
  Terminating. Each `mountedCopies` entry makes the birth Job
  copy Secret `<name>` to `mounted/<ns>/sa/<sa>/<name>/e<epoch>` in each region.
- **synced, `template`** (SEC-219) — the target Secret's `type`, `labels`,
  `annotations` and `data`, rendered as the ExternalSecret's `target.template`
  (engine v2). Each `data` entry is a template over the value, `{{ .password }}`,
  and over each joined value, `{{ index . "<name>" }}`; text around them is
  kept (`postgresql://app:{{ .password }}@host/app`). Labels, annotations and
  data are strings (quote `"true"`). Without `template` the ExternalSecret is
  as before.
- **synced, `copies`** (SEC-219) — each entry (`name`, optional `namespace`,
  optional `template`) is one more ExternalSecret `<name of the copy>` of the
  same value, register id and remote key, in the value's own namespace,
  through SecretStore `openbao`. A copy that names another namespace is
  refused: there the namespace's store reads only its own prefix, and a value
  read in another namespace is written through by its producer (SEC-225).
- **synced, `join`** (SEC-219) — names of other synced values of the chart;
  every ExternalSecret of this value (its own and its copies) also carries
  each joined value, under its name, so one Secret holds several values, each
  under its own key (with `template.data` under the keys the reader expects).
  A joined value is born (Password and PushSecret) and renders no
  ExternalSecret of its own, so it takes no `registerId`, `template`,
  `copies`, `join` or `mountedCopies`.
- **synced, `source: external`** (SEC-228) — a value given from outside (a
  cloud credential, a value another chart produces). No Password and no
  PushSecret, in any region: the ExternalSecret `<name>` (and each copy)
  only reads `openova/apps/<ns>/<name>/e<epoch>`, with `template` and `join`
  as above, and carries the annotation `secrets.openova.io/writer`, from the
  required `writer`: who writes that path (printable text). The register
  entry of `registerId` names the same writer. While the path is absent the
  ExternalSecret is not ready and writes nothing (below), so the value is
  never generated. It takes no `length`, `symbols`, `sharedAcrossRegions`,
  `mountedCopies` or `seedFrom`, and joins only external values (a joined
  one takes no `writer`: one writer writes every path of the Secret). Raising the epoch
  reads a new path: its writer writes it first. `source: generated` is the
  default, byte for byte.
- **synced, `seedFrom`** (SEC-254) — as for a mounted value: `name` and
  `key` of a Secret of the value's namespace that holds the value today, the
  same checks and the same rules (the Secret's key where the path is absent,
  a new random value of `length` and `symbols` only when the Secret does not
  exist, a value the store holds never read against it or replaced). No
  Password and no PushSecret: a PushSecret beside it could write a random
  value first. The seed Job `<release>-secrets-seed-<hash of its plan>` (the birth
  script, mount `secret/`, the same ServiceAccount, Role `<release>-secrets-birth-seed`
  and API token) is the value's one writer, create-only, at
  `openova/apps/<ns>/<name>/e<epoch>` (key `password`): here, and for a
  shared value of the primary in every peer through the peer trust (role
  `secrets-birth-<ns>`), so its namespace is then in bp-openbao
  `peerTrust.birthNamespaces`. bp-openbao grants role `secrets-birth`
  `create` on `secret/data/openova/apps/<its namespace>/*` and `read` on its
  metadata, and a peer's `secrets-birth-<ns>` `create` there. The
  ExternalSecrets, `template`, `copies` and `join` are as without it; a
  joined value takes it too. A `mountedCopies` entry stays in the birth Job,
  which mounts Secret `<name>`: it starts once that Secret exists, and
  copies its key `password` as it is then (on a Sovereign that runs the
  chart today, the Secret that existed before the store held the seed).
- **synced, `seedFrom`, shared, `pushToPeers`** (SEC-341) — the seed Job
  writes this region only, and the primary renders PushSecret
  `<name>-e<epoch>`: key `password` of Secret `<name>` (which the
  ExternalSecret writes from the seed) into ClusterSecretStore `vault-<peer>`
  of each peer at `openova/apps/<ns>/<name>/e<epoch>`, `IfNotExists`,
  `deletionPolicy: None`. External Secrets retries it until the peer
  answers, and the peer's ExternalSecret reads that path; the peer's birth
  Job of a `mountedCopies` entry starts once its Secret lands. No value
  joins such a value, and its `template.data`, if given, holds
  `password: "{{ .password }}"`. The namespace's peer role
  (`peerTrust.birthNamespaces`) is then not used. It takes `readers`
  (SEC-224), and no Job writes a peer's store for them: the primary's seed
  Job writes the value and its readers' paths with reach `self`; a peer's
  seed Job (no deadline) mounts the Secret its ExternalSecret wrote from the
  pushed value (plan source `received:<file>`, never written there) and
  writes each reader's path, create-only, from it, as role
  `secrets-birth-readers-<ns>`. A reader's path there is never generated.
  That peer's bp-openbao `birthReaders` must list the paths; the chart
  reads the list as `openova.secrets.birthReaders` and fails the render
  naming the missing entry. A new epoch writes new paths; nothing old is
  deleted.
- **A birth Job that only copies** (SEC-341) — a plan whose every line is a
  `mountedCopies` copy (a single region with no other value, or a region
  that is not the primary) has no `activeDeadlineSeconds`: its Pod waits for
  each Secret, a volume that is not optional, however late it lands (a
  peer's value comes over the cluster mesh). No other Job has a deadline
  either: each waits for its store to bind its ServiceAccount (below).
- **synced, `seedFrom`, `readers`** (SEC-225) — a value read in another
  namespace is written through by its producer (ADR-0018 S20, as SEC-192).
  Each entry names the reader: `namespace` (not the value's own), `name`
  (the reader's Secret, the name of its value there), `keys` (that Secret's
  keys) and `chart` (the reader's chart). The seed Job writes the value,
  create-only, at `openova/apps/<namespace>/<name>/e<epoch>` (key
  `password`) in each region the value reaches, as role
  `secrets-birth-readers-<ns>`; bp-openbao `birthReaders` lists those paths
  for the namespace (its policy, role and peer policy). The reader reads its
  own prefix: in its chart the value `<name>`, `source: external`, the same
  epoch, its `template` giving `keys`; the log names chart and keys. No
  namespace reads another's prefix, and the Job reads nothing at a
  reader's path: it probes it with a create that cannot succeed (a
  check-and-set version that is never current), so a path that the value's
  own path here disagrees with (one holds a value, the other none) fails the
  run before anything is written (exit 1): raise the epoch, and the readers'
  with it. Only a seeded value takes readers (its seed Job is its one
  writer); a region that writes no reader line logs in as `secrets-birth`,
  as before.
- **`perRelease: true`** (SEC-264) — for a Blueprint with several releases
  in one namespace (WordPress: an Application per release). The value's name
  is `<release name>-<name>` wherever it names an object or a path: its
  store path (`mounted/<ns>/sa/<sa>/<release>-<name>/e<epoch>`,
  `openova/apps/<ns>/<release>-<name>/e<epoch>`), its Password and
  PushSecret, its ExternalSecret and Secret, each copy (`<release>-<copy>`)
  and the Secret a `mountedCopies` entry reads. A joined value keeps its key
  in the Secret (its name in the chart) and is read at its own path. That
  name is at most 63 characters of `[a-z0-9-]` (a DNS label; a Helm release
  name may hold 53 characters and dots) and is no other value's name. `readers` is
  refused: a reader's path has one value. Not per release: `serviceAccount`,
  `seedFrom` and the stores (`openova.secretStores`). Absent or `false`: as
  before, byte for byte.
- **`onlyWithPeers: true`** — a value that only a Sovereign of two or more
  regions has (a key one region signs with and another checks). A call whose
  `peers` is empty renders nothing of it, as if the entry were not in the map;
  a call that names peers renders it as any other value. So the chart keeps one
  map, `.Values.generatedSecrets`, and passes that same map in both cases: a map
  merged in the template would hide from a reader of the chart, and from the
  guards, which values the library receives. A value that joins it is
  `onlyWithPeers` too: without peers the join names a value that is not there
  and the render fails. A synced value of it that the regions share is joined
  by none. Absent or `false`: as before, byte for byte.
- **The birth identity is always per release**: ServiceAccount
  `<release>-secrets-birth` (the birth and seed Jobs run as it) and, with a
  seed, Role and RoleBinding `<release>-secrets-birth-seed`, whatever
  `perRelease` says, so several releases that use the library install into
  one namespace (an Organization's: `bp-stalwart-tenant` and each
  Application release beside it). Helm refuses to install an object another
  release owns; a fixed name made the second release fail. Each name is at
  most 63 characters of `[a-z0-9-]` (`openova.secretsReleaseName`): a
  release name of at most 49 characters, 44 with a seed, and no dot.
  bp-openbao's birth roles (`secrets-birth`, `secrets-birth-readers-<ns>`,
  `org-birth-<tier>`) bind the service accounts `secrets-birth` (a release
  whose library came before) and `*-secrets-birth`; Kubernetes auth matches
  each as a glob. The Job's name hashes its ServiceAccount too: an upgrade
  that renames the account runs a new Job (a Job's template cannot change in
  place), which writes nothing the store already holds.
- **A store that does not bind the account yet.** Nothing orders a
  bp-openbao upgrade before a chart built with this library (an
  Organization's `bp-stalwart-tenant` follows the newest chart, and each
  chart publishes on its own), and a bp-openbao from before binds only
  `secrets-birth`. So a Job whose login this region's store refuses with
  `service account name not authorized` (403) logs in again every 30 s
  (`LOGIN_WAIT_SECONDS`) with its token read anew, writes nothing meanwhile,
  and goes on once the store's reconciler writes the new binding. No Job has
  an `activeDeadlineSeconds`, so a late store never leaves a Failed Job that
  no chart bump would run again. Any other refusal of the login fails the
  run (exit 1) as before.

```yaml
generatedSecrets:
  object-store-credentials:
    delivery: synced
    source: external
    registerId: <register entry>
    writer: "the hand-over Job, as sovereign-ops"
    epoch: 1
    join: [s3-secret-key]
    template:
      data: {cloud: 'aws_access_key_id={{ .password }} aws_secret_access_key={{ index . "s3-secret-key" }}'}
  s3-secret-key:               # joined, external: read, never born
    delivery: synced
    source: external
    epoch: 1
```

```yaml
generatedSecrets:
  shared-pg-harbor:            # the role Secret of a database operator
    delivery: synced
    registerId: <register entry>
    epoch: 1
    template:
      type: kubernetes.io/basic-auth
      labels: {cnpg.io/reload: "true"}
      data: {username: harbor, password: "{{ .password }}"}
    copies:
      - name: harbor-db        # same namespace; its own keys
        template:
          data: {password: "{{ .password }}", uri: "postgresql://harbor:{{ .password }}@pg-rw:5432/harbor"}
  powerdns-api-credentials:
    delivery: synced
    registerId: <register entry>
    epoch: 1
    join: [webserver-password]
    template:
      data:
        api-key: "{{ .password }}"
        webserver-password: '{{ index . "webserver-password" }}'
  webserver-password:          # joined: born, no Secret of its own
    delivery: synced
    epoch: 1
```

The render fails on a missing or unknown `delivery`, a synced value without
`registerId` (or a mounted one with it), a mounted `scope: sa` value without
`serviceAccount`, `for` on a synced or a shared value or without the names of
a namespace and a service account, `mountedCopies` on a mounted value, an epoch below 1, a
name outside `[a-z0-9-]+`, a shared value for peers without `self`, a join of a
generated synced value that is shared with peers, `key` or
`placeholder` on a synced value, an empty or malformed `key`, a `placeholder`
that is not a boolean, a placeholder with `length` or `symbols`, a
`namespace` that is not a namespace name (a DNS label; an empty string too),
and (SEC-219) `template`, `copies` or `join` on a mounted value; a template
field other than `type`, `labels`, `annotations` and `data`, a value in them
that is not a string, a malformed data key or type; a copy without a name, of
an unknown field, with a name that is not a Secret name, that is a value's
or an earlier copy's, or in another namespace; a join of an unknown or
mounted value, of the value itself, of `password` or of one value twice; a
joined value with its own `registerId`, `template`, `copies`, `join` or
`mountedCopies`; `mountedCopies` with template data whose `password` is
not `{{ .password }}`; and (SEC-226, SEC-254) a `seedFrom` that is not a
map of `name` and `key`, a name that is not a Secret name, a key that is not
a Secret key, and `seedFrom` on a placeholder; and (SEC-228) a `source`
other than `generated` and `external`, `source` or `writer` on a mounted
value, `writer` on a generated value or on a joined one, an external value
without `writer` (or with one that is blank, not a string or not printable),
with `length`, `symbols`, `sharedAcrossRegions`, `mountedCopies` or
`seedFrom` (SEC-254), and a join of a value of the other source; and
(SEC-225) `readers` on a mounted, external or unseeded value, a list that
is empty or not a list, an entry that is not a map or has another field, a
reader namespace that is not a namespace name or is the value's own, a name
outside `[a-z0-9-]+`, keys that are empty, not Secret keys or repeated, a
chart that is not a chart name, and one reader path for two values; and
(SEC-264) a `perRelease` that is not a boolean, a per-release name (or a
copy's) longer than 63 characters or outside `[a-z0-9-]`, one that is the
name of another value, and `readers` on a per-release value; an
`onlyWithPeers` that is not a boolean; and (SEC-341)
a `pushToPeers` that is not a boolean, and on a shared seeded value of
`pushToPeers` `readers`, a value that joins it and template data whose
`password` is not `{{ .password }}`.

## Configuration

`.Values.openova.secrets` of the consumer (all optional): `openbaoAddress`
(default `http://openbao.openbao.svc.cluster.local:8200`), `openbaoNamespace`
(default `openbao`), `birthImage` (default the Harbor proxy of
`curlimages/curl:8.10.1`), `dbBinderImage` (default the Harbor proxy of
`alpine/k8s:1.31.4`, which carries kubectl, curl and jq).

A namespace whose Job writes shared values into the peers (not with
`pushToPeers`) is listed in
bp-openbao `peerTrust.birthNamespaces` of every region. A namespace whose
seed Job writes through to readers (SEC-225) is an entry of bp-openbao
`birthReaders` of every region, `{namespace: <ns>, readers:
[<reader namespace>/<name>, ...]}`. A chart whose pushToPeers value has
readers sets `openova.secrets.birthReaders` to that same list of its region
(a list; a peer's render fails without the namespace's entry).

## Operations

- **The Job failed with exit 1**: nothing was written (a region was not
  reachable or refused the login or the `create` right); the Job retries.
- **The Job failed with exit 3**: something was written and the run failed
  after it, or a peer was missing a value that this region holds; the log
  names the region. Raise the value's epoch: the new path is written fresh in
  every region and the pods roll to it.
- **Network**: the library renders no network policy (the policy chart owns
  them). The Job's pods carry `app.kubernetes.io/name: secrets-birth`;
  bp-openbao's peer ingress admits them on 8200 from any ClusterMesh cluster.
  A namespace whose egress is closed, and a single-region Sovereign, admit the
  Job to OpenBao through bp-plane-isolation. A Job with a seed also dials the
  Kubernetes API (`kubernetes.default.svc:443`); where egress is closed it
  fails with exit 1 and names the Secret it could not read.
- **A Secret that Helm kept** (SEC-228, fact X3 of the spike SEC-227). A
  roll-out that stops rendering a Secret with `helm.sh/resource-policy: keep`
  and renders a synced value of the same name: what External Secrets 0.16.2
  (the version `platform/external-secrets/chart` pins) then does, tested by
  `chart/tests/eso-takeover/` in its own envtest suite:
  - it **takes the object over**: the same object (uid), its controller owner
    the ExternalSecret; the data is the store's keys only, or with
    `template.data` the template's keys only: a key only Helm wrote is
    dropped either way (0.10.7 kept it under `template.data`); Helm's labels
    and annotations, `keep` too, stay (T1, T2);
  - a template's `type` is set on the object, and a Secret's type cannot
    change: a template with another type than the kept Secret's own (say
    `Opaque` over `kubernetes.io/basic-auth`) is refused, the ExternalSecret
    is not ready and the Secret stays Helm's (T3); a template with the kept
    Secret's type, or with no type (the object keeps its own; 0.10.7 refused
    it), takes it over (T4, T7);
  - while the store's path is absent the ExternalSecret is not ready and
    writes nothing: a kept Secret keeps Helm's value, and none is created
    (T5, T6). This holds because the library sets no `deletionPolicy`
    (default `Retain`).

  Read, not tested (envtest runs no garbage collector): once taken over, the
  Secret is deleted with its ExternalSecret; `keep` guards it only from
  Helm. The first roll-out watches, per Secret: the ExternalSecret's Ready
  condition; the Secret's uid before and after (the same: taken over, not
  recreated) and its owner; its type; the keys left from Helm; and whether
  the value changed (a value the store holds that differs from Helm's
  reaches the pods only when they restart).

## Tests

- `chart/tests/render.sh` — every template, every refused input (helm, awk);
  R11 to R13 and F25 to F44 the template, copies and join of SEC-219; R14 and
  F46 to F51 the seedFrom of SEC-226; R15, R16 and F52 to F66 the source
  external of SEC-228; R17, F45, F67 and F68 the seedFrom of a synced value
  (SEC-254); R18 and F69 to F82 the readers of SEC-225; R20 and F83 to F88
  the perRelease of SEC-264; R21 and F89 to F92 the pushToPeers of SEC-341
  and the birth Job that only copies; R20 and F93 to F95 the birth identity
  per release; R22, F90, F96 and F97 the readers of a pushToPeers value
  (SEC-224): the primary's plan, the peer's reader step, a peer without
  `birthReaders`; R24, F99 and F100 `onlyWithPeers`.
- `chart/tests/db-binder.sh` — `openova.dbBinder` (SEC-290): the roles
  ConfigMap, the binder's identity and Job, every refused input (B1 to B4,
  F1 to F14), and the Job's script run under stand-ins for kubectl and
  OpenBao (S1 to S6): the order of its steps, the exact setup statements and
  OpenBao payloads, the management password in no log, argument or file left
  behind, and nothing changed when a wait or a step fails.
- `chart/tests/db-regions.sh` — the engine across regions (SEC-291): the
  objects of each region and of the switch both ways (R1 to R7, the test
  consumer included), the rotator's script under stand-ins for OpenBao, the
  API and the clock (S1 to S5: every combination of views, role, copies and
  age; the fake clock and the bound; two regions over a switch and a
  failover), and the reaper (S6, every combination of name, mark, validity
  and dependencies).
- `chart/tests/one-namespace.sh` — four releases in one namespace (two of a
  per-release fixture, `bp-stalwart-tenant`, `bp-powerdns-admin`): no kind
  and name twice, and each Job runs as its release's own ServiceAccount,
  bound by its own Role and RoleBinding.
- `chart/tests/eso-takeover/run.sh <work directory>` — fact X3 (above):
  `x3_test.go` (T1 to T7) in the envtest suite of the pinned External
  Secrets. It builds External Secrets, so no workflow runs it: run it again
  when the pin moves.
- `chart/tests/eso-peer-push/run.sh <work directory>` — why a shared synced
  value is pushed to the peers from the primary's own Secret:
  `peer_push_test.go` (P1 to P4) runs the push controller of the pinned
  External Secrets against a peer store that is not reachable at first, or
  holds another value. No workflow runs it either.
- `chart/tests/birth-live.sh` — the birth script against two real OpenBao
  servers configured by bp-openbao's own reconciler: present in every region
  after one run, a second run changes nothing, the create-only rights, the
  failures that name a region, a named key, a placeholder that a later
  writer replaces and the Job never writes again, and a named namespace: a
  Job of the release's namespace is refused its path, the Job there writes it;
  L10 seedFrom against a Kubernetes API stand-in (a KV mount at the API's
  path, its token's policy the rendered Role less the Secret of the path
  that holds a value): seeded, fresh (43), already present and unread, a
  second run with the token revoked, and refused with nothing written (not
  even an absent path before the seed): a Secret without the key, an empty
  value, a value with a trailing newline, a 403; L11 seedFrom on a synced
  value (SEC-254): its seed Job writes below `secret/` with the rights
  bp-openbao renders, here and in the peer, and role `eso-ns` reads the seed;
  L12 readers (SEC-225): the seed Job, as the rendered role
  `secrets-birth-readers-acme`, writes the seed to its readers' paths here
  and in the peer, a new value to an unshared one's reader here only; each
  reader's `eso-ns` reads its own prefix and no other; the Job creates there
  and reads nothing, and role `secrets-birth` cannot; a second run writes
  and reads nothing; a reader that lost its value, a reader path another
  wrote and a path `birthReaders` does not list fail with nothing written;
  L13 perRelease (SEC-264): two releases of one chart in a namespace each
  write their own value in both regions, and the Pod's account reads it as
  the rendered policy `workload`; L14 a store from before the per-release
  account (role `secrets-birth` binds only `secrets-birth`): the Job waits
  with nothing written, and writes in both regions once the role binds
  `*-secrets-birth`; a login refused for another reason still fails at once.
