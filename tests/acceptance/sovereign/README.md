# Sovereign acceptance suite (ADR-0015 D9)

> **Function is the acceptance criterion.** This suite is the definition of
> "ready end to end" for a Sovereign. It drives the live Sovereign API the
> way the console does, and checks that things work: the app serves, takes
> writes, and moves between regions. That a resource exists is not enough.
> Refs #7067, [ADR-0015](../../../docs/adr/) D9. Pillars 1 and 3.

## Run it

```bash
# Read-only. Works out the Org, Environment and Regions, and checks every endpoint
# the run uses. The API client refuses any non-GET call in this mode.
ACCEPT_MINT=1 scripts/acceptance-sovereign.sh hw307 --discover

# The real run. Installs, writes, moves, moves back, deletes.
# --record writes docs/ledger/acceptance/hw307-<run_id>.json
ACCEPT_MINT=1 scripts/acceptance-sovereign.sh hw307 --record
```

| Variable | Default | Meaning |
|---|---|---|
| `CATALYST_SESSION` | — | Value of an owner `catalyst_session` cookie. Never printed. A run may outlive it (a minted session lives 3 hours): when the console answers a call HTTP 401, the suite mints one with the same issuer and e-mail from the Sovereign's own signer, read with `kubectl exec` from `catalyst-api` of the first region that gives it (`internal/suite/signin.go`), and sends the call once more; a second 401 fails the call with its own message. |
| `ACCEPT_MINT=1` | off | Use this when `CATALYST_SESSION` is unset. The script mints a session with the same claims as PIN login. It reads the signer from region A's `catalyst-api` with `kubectl exec` and pipes it straight into the minter, so the key never touches disk. |
| `ACCEPT_KUBECONFIG_A` / `_B` | `~/.kube/sovereigns/<env>-a.yaml` / `-b.yaml` | A starts as Primary, B as Standby. |
| `ACCEPT_CONSOLE` | `https://console.<env>.omani.works` | |
| `ACCEPT_REGION_IPS` | each region's `edgeAddress` and `consoleAddress` in the network registry; without them `CILIUM_LB_IPAM_CIDRS` of the bootstrap kit (TEMPORARY) | `regionA=ip,ip;regionB=ip`. Used by the DNS assertion. |
| `ACCEPT_ORG` / `ACCEPT_ENVIRONMENT` | discovered | Discovery picks the Sovereign's own (`kind=internal`) Org and that Org's only multi-region Environment, or its only one-region Environment with the capability `single-region`. |
| `ACCEPT_JOURNEYS` | `J1,J2,J3,J4,J5` | `J1,J2,J5` with the capability `single-region` or a workload region. |
| `ACCEPT_WORKLOAD_KUBECONFIG` / `_REGION` / `_CLASS` | empty | `--workload-kubeconfig`, `--workload-region`, `--workload-class`: a region that runs Applications and no control plane. All three or none; see "A workload region of another cluster class". |
| `ACCEPT_INSTALL_TIMEOUT` / `_MOVE_` / `_DELETE_` | `25m` / `20m` / `10m` | |
| `ACCEPT_COMMIT_BUDGET` | `5s` | Maximum wall time for one WordPress write. |
| `ACCEPT_KEEP_ON_FAIL=1` | off | Skips J5 cleanup after a failure, so the app stays up for debugging. |
| `ACCEPT_INSECURE_APP_TLS=1`, `ACCEPT_DNS_SERVER`, `ACCEPT_WP_TABLE_PREFIX` | off, system resolver, `wp_` | |
| `ACCEPT_MANIFEST`, `ACCEPT_RUN_IN`, `ACCEPT_CAPABILITIES`, `ACCEPT_CANDIDATE_ID`, `ACCEPT_REPO_ROOT`, `ACCEPT_NODES_REQUESTED`, `ACCEPT_PROVIDERS_REQUESTED`, `ACCEPT_HOLD_HOURS` | empty, `cloud`, empty, empty, `.`, empty, empty, empty | The gate checks. See "Gate checks" below. |

Exit codes: `0` PASS, `1` an assertion failed, `2` usage error or a gate manifest that cannot be used, `3` harness error, `4` NOT MEASURED (the discovery could not reach the Sovereign after its retries; see "When the Sovereign cannot be reached").

In CI, use `.github/workflows/foundation-gate.yaml` (`workflow_dispatch` or
`workflow_call`). It needs the `ACCEPTANCE_KUBECONFIG_A/B` secrets, and a
runner that can reach the Sovereign apiservers.

## A Sovereign with one region

A cloud pack is first proven by a Sovereign with one region. The capability
`single-region` tells the suite that the run is on one. The mode is declared and
never guessed: without the word both kubeconfigs are required, so a two-region
run that lost its second kubeconfig stops instead of passing as a one-region run.

`scripts/acceptance-sovereign.sh` always passes two kubeconfigs, so call the
binary, with the session in `CATALYST_SESSION`:

```bash
sovereign-acceptance run --env <env> --kubeconfig-a <file> \
  --capabilities single-region,previous-wipe \
  --deployment <id> --nodes-requested <region>=<count> \
  --previous-deployment-id <wiped id> --previous-wipe-orphans <count> \
  --run-in cloud --manifest <exported manifest> \
  --candidate-id <id> --repo-root <candidate>
```

The manifest is the JSON export described in "Gate checks" below. Without it no
gate check runs.

In this mode the console topology must list exactly one region, J1 creates the
Application with the topology `singleton`, and its placement holds one target, the
Primary. The default journeys are J1, J2 and J5. D0.10 (the mesh) and J2.5 (the
replica) need a second region: the record holds no step for them, and never
counts them as passed.

The run stops with exit code `3` before any step when it also has
`--kubeconfig-b`, `--region-b`, the capability `multi-region`, or the journey J3
or J4.

Such a run is judged by CLD-G14 on Hetzner, by CLD-G16 on AWS and by CLD-G20 on
Huawei. They are the same seven steps with another provider: the deployment is
named and has one region, the provider is the expected one, the nodes asked for
are Ready, the bootstrap kit is Ready, J1 passed, J5 passed, and the wipe of the
previous deployment left no orphan. CLD-G20 runs only with the capability
`single-region`, because a normal run on Huawei is on a pair of regions.

## A workload region of another cluster class

A Sovereign may have a region that runs Applications and no control plane, for
example a managed cluster. Three values name it, all three or none: its
kubeconfig, its region id and the class file it is judged against. Add them to
the flags of a normal run:

```bash
sovereign-acceptance run <the flags of a normal run> \
  --workload-kubeconfig <file> --workload-region <region> \
  --workload-class infra/providers/huawei/cluster-classes/cce-standard-vpc.yaml \
  --journeys J1,J2,J5
```

NET-G17 then judges that region too, with the same probes and against its own
class file. A class with `mayHostControlPlane: false` is accepted for this region
alone; the control-plane regions keep the class
`platform/cluster-classes/reference-k3s-cilium.yaml`. J1, J2 and J5 place the
Application with the topology `singleton` in the workload region and look for its
workloads there. The Application objects, the console and everything else of the
control plane are read on the control-plane regions, which the topology and the
mesh steps count without the workload region. The record holds the region, its
class and the class file in `subject.workload_region`.

The run stops with exit code `3` before any step when only some of the three
values are given, when the class file is not one of the checkout of `--repo-root`,
when the region or the kubeconfig is also one of the control plane, when the run
is `--run-in self`, or when the journey J3 or J4 is requested: there is no second
region to move the Primary to.

The unit tests judge a fake cluster. The class of a real managed cluster is proven
by the record of a run against one, and by nothing else.

## Part two: the end of the cutover, judged as the owner

`run --part two --partial <file>` judges an installation after its parent has let go. It holds no
login to a cluster and no file of the parent: it uses the public addresses of the installation and a
mailbox of the gate's own, signs in as the owner with the code mailed there, and reads what an owner can
read. It refuses to start with a login to a cluster (`--kubeconfig-a`, `-b`, a workload region's, or
`KUBECONFIG`), inside a cluster, or with a session it did not sign in for (`CATALYST_SESSION`).

| Variable (flag) | Default | Meaning |
|---|---|---|
| `ACCEPT_PART` (`--part`) | empty: the whole run | `one` or `two`. |
| `ACCEPT_PARTIAL` (`--partial`) | — | The partial record of part one, `<env>-<run>.partial.json`. Same environment, candidate, run and capabilities, or the run is refused. |
| `ACCEPT_PARTIAL_SHA256` (`--partial-sha256`) | — | The seal of that record: the SHA-256 of its bytes in 64 hexadecimal digits, made as the last step of part one, after the rows of the checks outside the suite. Other bytes are refused. |
| `ACCEPT_OWNER_MAILBOX_FILE` (`--owner-mailbox`) | — | The file of the gate's mailbox, one JSON object: `address`, `imap` (`host:port`, TLS), `password`, `folder` (the folder the codes are filed in, for example `INBOX`; a file without it is refused) and `user` (absent: the address). The folder is opened read only. No value of it is printed. |
| `ACCEPT_OLD_LOGINS` (`--old-logins`) | — | The folder with the logins the parent had, one `*.kubeconfig` per region. Part two finds a file by its digest, uses it only for the one question whether it is refused, and deletes the files at its end, also when it refuses to start. A run that is killed leaves them: the caller removes the folder. |
| `ACCEPT_PARENT_CONSOLE` (`--parent-console`) | — | The parent's console with its path prefix. The owner signs in there too, with a code of its own, and reads the custody report. `--parent-custody <file>` takes its place. |
| `ACCEPT_CHAIN_WAIT` (`--chain-wait`) | `2h` | How long part two waits for the end of the chain. |

It writes the word of the chain to `<record dir>/chain`: `complete`, `failed`, `halted` or
`not-ended`. With any word but `complete` it ends with exit code `3` and writes no record.
Else it writes the one record of the run, `<env>-<run>.json`, joined by `record_join.go`: a check that both
parts judged keeps the worse result, a status that is not known is the worst, and a check that the manifest gives to
`both` and that part one never judged is refused before the first sign-in. The step of a check is `<check>.P<n>`. A clause that cannot be judged
from here is SKIP with `NOT JUDGED: <reason>`; the check is then not PASS, and a `required` check that is
not PASS fails the run.

| Check or step | Judged from | What must hold | NOT JUDGED |
|---|---|---|---|
| D0.21 to D0.23 the sign-in | `POST /api/v1/auth/pin/issue`, the mailbox, `POST /api/v1/auth/pin/verify`, `GET /api/v1/whoami` | The console mails the code, and its answer does not hold it: an answer with the code fails the step at once. The session is the owner's and names this installation. Only a mail that names this console counts (its sign-in page, or "sign in to" its domain); every new one is looked at. A refused or missing code is followed by a new one, three in all | |
| D0.24, D0.25 the chain | `GET /api/v1/sovereign/cutover/status` | The chain ended complete; after its end a new code signs in, and the status is read with that session | |
| D0.26 every region | The console's lists of clusters, HelmReleases and Nodes | Every region of part one is in the answer with its releases, and no further one but the workload region that part one recorded, which is named and not judged. Each region shows one Node that is Ready and whose kubelet was heard after `step.parent-release.finishedAt` and at most 15 minutes ago; it is read again for ten minutes. The list keeps the last rows of a region the console lost, so rows without that proof are not taken | |
| D0.27 the same release | The HelmReleases | Every release that part one recorded is there with the same chart version. One that is gone fails, but in the namespace of an Organization as part one recorded them | |
| SOV-G02 | The status: `overall`, the six step records, `releaseHold.*`, `retryCalls` | Complete, no repeat by hand, the pause as requested, in time, part one ended before the parent release began | The time of the create call, when part one did not record it |
| SOV-G05 | The parent's `GET /api/v1/deployments/{id}/custody`; the marks `release.*`, `sessionKey.id`, `custodyHolder`; the JWKS; a session of before; each old login at the API server of its region | The report is whole, later than the release and names no hold; every mark is `done` for every cloud; one session key, the new one; the old session is refused; each old login is refused. In the installation's report: no first-boot unit is still set to let an address of the parent in, no region holds the account it signed in with, and no further region holds the first login of its hand-over account (`kube-system/handover-peer`), the second login the parent had to it. That login is not given to this gate, so nothing tries it: the installation's report alone says that its Secret is gone | A fact of the report as said below. An old login when its API server does not answer, does not prove itself by the login's own authority, or answers something that is neither yes nor no |
| SOV-G07 | The status: `attempts`, `proof.*`; the installation's report | One attempt, every probe passed inside the hold, the hold covered every region for its floor and for the length this installation is set to; the pull Secret of each region holds no login of the origin registry. It is one named Secret per region; others are not looked at | A fact of the report as said below |
| SOV-G08 | The parent's custody report; the installation's report | No standing loop; in each region no call that carried the parent's valid signature since `step.parent-release.finishedAt`, one that was refused or not served counts too: the calls on record, the proof on record and the present log, all three. It shows no call with the signature this installation was born with, not that nobody tried: a parent with a renewed signing key or an expired token counts as nobody. A region that runs no API of its own passes on that word of the report, which part one held against the cluster, when another region's API could be judged | A fact of the report as said below; a call that came while the parent's key could not be read; no region that runs an API; no proof on record, or one of another release or of less than ten minutes; a present log that was not read or holds less than ten minutes |
| FND-G04 | The HelmReleases and Pods of every region | Every release Ready, no crash loop | |
| FND-G06 | Public HTTPS | Every front door answers with a trusted certificate, and every region serves the console at its own address | |
| CMP-G27, from 30 hours on | The posture route; the console's lists of Pods, ReplicaSets, Jobs, Deployments, StatefulSets and DaemonSets; the metrics store, the default data source of the installation's Grafana, opened by the owner's single sign-on | The efficiency of a sample of the workloads older than 25 hours is the value recomputed from a day of their usage and their requests, and at least one has a value; a workload with less than a day has none and a reason. A store without a series of any running Pod of the region fails | |
| INF-G11, from 30 hours on | The console's lists of Machines, MachineRuns and PolicyReports of every region | In each region a scan of the nodes has succeeded, and every node has a vulnerability report that names its database, not older than seven days. A workload region has no part in it: the step names it in `not_judged` | |
| P2.1 to P2.5 | The console's API and the Application's address | An Application is installed, opened and removed | |

**Never green without a judgment of its own.** The record passes only with a PASS of part two for every check the
manifest gives to part two. A check that part two skipped is SKIP and fails the record. Part two refuses to join its
results, and writes no record, when one of its checks has no result. It refuses a partial record that already
holds a result of a check that only part two judges, before the first sign-in.

**A second reading.** A read of a check that needs an age may get no answer, or HTTP 429 or 5xx. Part two then reads the whole
check once more after ten seconds; the second reading is the result, and its steps state the reason in
`first_reading`. An answer that is wrong is never read again.

**A check that needs an age.** A check that a fresh installation cannot answer has the method `NeedsAge`
(`internal/suite/registry.go`). Part one never judges it, whatever the manifest says of its part; `one` and `both` are
refused. Part one writes into its record from when on the youngest region is old enough for all of them (`part_two_from`),
and part two refuses to start before that, before any mail is asked for: exit code `3` and no record. In a whole run
the check runs with the others, and fails when the installation is too young. CMP-G27 signs in to Grafana as the owner does in a browser: the first
such sign-in makes the owner's user there.

An old login is **refused** only when the server first proves itself by the certificate authority inside that
login and then answers HTTP 401 with a Kubernetes Status. HTTP 403 means the server still knows the login:
that is a FAIL, as a 2xx is. A time-out or another server is never read as a refusal.

A read of the console that gets no answer, HTTP 429 or 5xx is made again, three times in all, ten seconds
apart. Any other answer is judged at once.

**The installation's report about its parent's access** is the field `parentAccess` of the cutover status route
(`docs/contracts/sovereign-parent-access.schema.json`). It gives SOV-G05, SOV-G07 and SOV-G08 what only a login to a
cluster shows, and it is the installation's own word. So it is checked in part one and judged in part two:

- **Part one** runs while a login exists and the parent is still in. In place of their own steps the three checks read
  each fact in the clusters and in the report (`parent_access_truth.go`) and fail when the two differ in four reads, 70
  seconds apart. A fact the report left out, did not read or read more than five minutes ago fails too.
- **Part two** judges the end state from it (`parent_access.go`): `out` passes and `in` fails. NOT JUDGED is: a region or
  a fact that is missing or `not-read`, a state that is not known, a fact read before `cutoverFinishedAt`, and one older
  than five minutes. The installation reads its facts anew at each call that finds them over a minute old, so at
  five minutes it no longer does. Part two reads it again for up to 15 minutes until every fact can be judged.

Four facts of the report say less, or more, than their name:

- **The requests.** The parent's routes stand on a public address, so a request on them is the parent's only when it
  carried the parent's valid signature. The API writes one line for each such call (`signed call of the parent`, with
  route, status and outcome), and that line alone is counted, by the installation, by part one and by a run without
  `--part`. The API knows its parent by the key this installation was born with: a parent with a renewed signing key
  or an expired token counts as nobody, so a pass says "no call with that signature", not "no attempt". A call that
  came while that key could not be read (`hand-over call refused` with `parent-key-unavailable`) may have been
  anybody's: it is no call of the parent, but while the log holds it no silence is proven and the fact is `not-read`.
  A region without a Deployment of the API is `no-api`: the kit runs the API in the first region, which answers for the
  others. It needs no log and no proof, part one looks for the Deployment itself, and at least one region must run an
  API and have its proof. An API that is there and does not run is `not-read`. The log of a container ends with the container. So the installation writes the silence into the
  cutover's record once, when it is proven: a log that begins at or before the release and reaches ten minutes past it
  (`parentSilence.<region>`: from, until, count; only the console's API writes it, and never a second time for one
  release). A call it has seen after the release is written there too (`parentCalled.<region>`: release, last call,
  count, how many were let in; written over only by the first call that was let in after others that were not). SOV-G08 fails
  for any call on record. Else it judges the proof and the present log together. Without the proof it is NOT JUDGED,
  however silent the present log is, and so it is with a present log of less than ten minutes. A present log that
  begins after the proof ends leaves a time nobody saw: the step passes on the proof and names that time in its
  evidence (`not_known_between`). A call in that time that no reading saw is not known to anybody: after the proof the
  log is read when somebody opens the page or asks for the status. Where only the container was started again, the
  installation reads the log of the container before it as well, while the kubelet has it; a new Pod has none.
- **The addresses** are the ones the settings of the first-boot units name. The cloud's firewall is not read there; the
  checks from outside (NET-G02) answer for it.
- **The hand-over account** of a further region (`kube-system/handover-peer`) is `in` while the Secret of its first
  login exists. The parent had that login too. It is read by name, never its data.
- **The pull Secret** may have lost the login of the origin registry before part one runs. Part one then sees that fact
  only as `out`, and a report that always says `out` about it would pass. This one fact rests on the installation's word.

Give the three checks `part: both`. A run without `--part` judges them in the clusters alone, as before.

## When the Sovereign cannot be reached

The discovery steps (D0, including D0.10 and D0.11) read the Sovereign over the
console API and the Kubernetes API of each region. A read that got no answer
(connection refused, reset or closed, a TLS handshake or read that timed out, a
broken exec stream, an early EOF), or an answer that means "try again" (HTTP 429
or 5xx, kubectl's `Error from server` with ServiceUnavailable, InternalError,
Timeout or TooManyRequests, an etcd timeout), is made again: at most 5 attempts,
with waits of 2, 4, 8 and 16 seconds, and none later than 2 minutes after the
first (`internal/retry`). Every other answer, such as 403, 404 or a check's own
verdict, is never retried. Once a target gave up, its later reads in the run get
one attempt until one succeeds. The journeys and the checks never retry, because
a call of theirs may write.

A run is **NOT MEASURED** when a discovery step failed only because a region or
the console gave no answer after the retries, and no discovery step failed on an
answer. It prints `NOT MEASURED: …` and `RESULT NOT-MEASURED`, exits with code
`4`, and writes no record even with `--record`: it is not a gate result, pass or
fail, and never one of the two runs that the pass rule pairs, because the pass
rule reads only the records in `docs/ledger/acceptance/` (and `validate-record`
refuses a record whose result is not PASS or FAIL). A discovery step
that failed on an answer is a measurement: that run is FAIL and is recorded
(`internal/suite/reach.go`). The workflow ends such a run with the annotation
"Gate run NOT MEASURED", commits nothing, and sets its output `result` to
`NOT-MEASURED`. Gate run 3 on hw307 (15 Nov 2026) is the case: one broken exec
stream (D0.10) and one TLS handshake timeout (D0.11) from the runner wrote a FAIL
record without an artefact list, and that record kept the next run from forming
a pair.

## What each step asserts

Every step fails fast with a precise message. A step that times out reports the
last state it observed, so the error says what the system was doing.

| Step | Assertion | How it is measured |
|---|---|---|
| D0.1 | The session is an owner session | `GET /api/v1/whoami` |
| D0.2 | Each kubeconfig is the region it claims, and both are in the registry | `SOVEREIGN_REGION_KEY` of the bootstrap variables per cluster (the ConfigMap `flux-system/sovereign-variables`, else the substitutes of the Kustomization `flux-system/bootstrap-kit`); `GET /sovereigns/{id}/regions`; the console topology |
| D0.3 | The Org is the Sovereign's own | `GET /api/v1/organizations` |
| D0.4 | That Org has an Environment spanning both regions | `GET /sovereigns/{id}/environments` |
| D0.5 | The Blueprint declares `active-hot-standby` | `GET /api/v1/catalog/{bp}` and its `/versions/{v}` |
| D0.6 | Records which images are delivered (what this run certifies) | `catalyst-system` Deployments in both regions |
| D0.11 | A run in the cloud measures the installation under test for the record's object `provision`, and compares the provider of each region with the one requested for it (`--providers-requested`). It runs last, after the checks | the bootstrap variables, the namespace `kube-system` and the nodes of each region; the ConfigMap `catalyst/self-sovereign-cutover-status` of region A |
| **J1.0** | A create with an unknown Org, Environment or Region each returns **422**, and nothing is created | 3 POSTs, then no namespace and no Application in either cluster |
| J1.1 | Create WordPress `accept-<ts>` with `active-hot-standby`, Primary A, Standby B → **201** | `POST /catalyst/v1/apps/instances`, the same body `NewInstanceDialog` sends |
| J1.2 | Application `Ready=True` (Unknown is not accepted), and placement reads A=Primary, B=Standby | `GET …/applications/{name}`, `…/placement` |
| J1.3 | A HelmRelease is `Ready=True` in **each** region | read from that region's cluster |
| J1.4 | Exactly one healthy CNPG Cluster per region. A's instance has `pg_is_in_recovery()=f`, B's has `t` | the region is the kubeconfig that returned the object, never a label |
| J1.5 | The app FQDN | `GET /catalyst/v1/apps/{uid}/endpoints` |
| J1.6 | The FQDN serves a **configured** WordPress (200, not `install.php`, has a WordPress fingerprint). If the installer shows, the suite completes it through its form first | HTTPS |
| J2.1 | The author credential authenticates | Creates an application password by piping a PHP script on stdin into the WordPress container. Password login is unusable because the chart sets OIDC `login_type=auto`. Checked with `users/me` over HTTPS |
| J2.2 | Publish a post with a unique marker in **< 5 s** | REST `POST /wp/v2/posts` (a blocked ADR-0004 synchronous commit shows up as a slow write) |
| J2.3 | Upload unique PNG bytes in **< 5 s** | REST `POST /wp/v2/media` |
| J2.4 | An anonymous read shows the marker, and the media is **byte-equal** (sha256) | HTTPS |
| J2.5 | **B's replica** holds the post and the attachment | `SELECT` on B's instance, inside `BEGIN READ ONLY` |
| J3.1 | Save placement with Primary B | `GET …/placement`, swap roles, `PUT …/applications/{name}` with `{placement:{targets,ownedDependencies}}`, which is the PlacementEditor Save |
| J3.2 | The **actual** primary is B: the Application's `dr.observedPrimaryRegion` is B and converged, and the Continuum's `status.primaryRegion` is B, converged, not in progress | `GET …/applications/{name}`, `GET …/continuums/{name}` |
| J3.3 | Jobs holds a `topology-transition` record for this app, started at or after the Save, with step rows that **all** say `succeeded` | `GET /deployments/{id}/jobs` |
| J3.4 | B's instance is the writer (`f`), A's is the replica (`t`) | psql `SELECT` |
| J3.5 | DNS for the FQDN answers **only** with B's addresses. If the two regions share an IP, the step fails because it cannot tell them apart | resolver; the answers are recorded |
| J3.6 | Every post written so far, and the byte-equal media, are served after the move | HTTPS |
| J3.7 | A new write in < 5 s succeeds, appears on B (writer) and replicates to A | REST and psql |
| J4.* | J3 again, back to A | |
| J5.1–2 | `DELETE …/applications/{name}` → 2xx. In **both** regions the Application, HelmReleases, CNPG Clusters, PVCs and the Secrets of its namespace named after it are gone, and the API GET returns 404; the failure names each object left, with its region | |

A requested journey that never ran counts as **SKIP**, and any SKIP makes the run FAIL.
A `discover` record never certifies a journey.

A `run` that requests no journey (`--journeys ''`) does not run D0.3, D0.4 and
D0.5, because only the journeys need what they resolve. Its record holds no step
for them and names them in `subject.discovery_not_requested`. A `discover` run
and a run that requests a journey run all three. An empty `ACCEPT_JOURNEYS` is
not an empty list: it means the default.

## Which assertions depend on the other ADR-0015 slices

The suite is written against the **target** contract. On hw307 today
(`--discover`, 2026-11-08) it fails at **D0.5**: `bp-wordpress-tenant@0.4.26`
declares only `[active-passive, singleton]`.

| Assertion | Waits on |
|---|---|
| D0.5 / J1.1: the Blueprint offers `active-hot-standby` | D2 (topology contract + per-region render) |
| J1.0: 422 on an unknown Org, Env or Region, and no namespace created | D4 |
| J1.1 `environment` field honoured; region ids `hw-…-rtz-prod` accepted | D3 / D4 |
| J1.3: HelmRelease Ready **in B** | D1 (region B reconciles from its own Git path) |
| J1.4: exactly one CNPG half **per region**, with B's in recovery | D2 (CNPG native distributed topology, render only the `self` half) |
| J1.6 / J2.4 / J3.6: media survives a move | D6 (replicated media store) |
| J1.2 / J3.2: `Ready` / actual primary in canonical region ids (today `dr` for some apps reports `me-east-215-a`) | D3 / D7 |
| J3.3: the `topology-transition` Jobs record (today 0 such jobs) | D8 |
| J3.5: DNS moves to the serving region; distinct per-region IPs | D2 (PowerDNS health-checked records) |
| D0.2 / D0.4 discovery without the TEMPORARY fallbacks | D3 (region registry endpoint), D4 (environments list) |

**TEMPORARY fallbacks.** Each one is named in its step's evidence. The region id
comes from the bootstrap-kit `SOVEREIGN_REGION_KEY` until
`GET /sovereigns/{id}/regions` exists. Environments come from
`kubectl get environments` (region A) until the console has a list endpoint.
Region IPs come from `CILIUM_LB_IPAM_CIDRS` when a region's network registry
publishes none and `ACCEPT_REGION_IPS` is not set.

## What the suite writes, and what it never does

It writes through the console API: one create, the placement PUTs and one
delete, plus the WordPress REST writes and the installer form. It writes with
`kubectl create`, `apply` and `delete` in gate checks CMP-G01, CTL-G04, CTL-G07, CTL-G08,
FND-G16, FND-G17, FND-G18, INF-G01, INF-G02, INF-G06, NET-G06, NET-G10, NET-G17, NET-G18, SEC-G01, SEC-G02, SEC-G03, SOV-G01 and SOV-G03 only. CMP-G01 creates a namespace `cmp-gate-<run>` of its own in the
first region, applies one Deployment with zero replicas in it, and deletes
that namespace before it ends. The restore drills of decision record 0036
each create a namespace of their own (`fnd-g16-<run>`, `fnd-g17-<run>` or
`fnd-g18-<run>`), restore into it, and delete it and wait until it is gone
before they end; none restores over live data. FND-G16 starts, in every
region, one Pod on a control-plane node that mounts `/etc/rancher/k3s`
read-only, fetches the newest etcd snapshot from the bucket and serves it in an
etcd of its own on `127.0.0.1`, which it lists with `kubectl exec`. FND-G17 and
FND-G18 read the object-store key Secret of their writer (the database Cluster,
the Git bundle CronJob) with `kubectl get secret` and create a copy of it in
their namespace; FND-G17 creates there one Cluster that recovers the newest
backup and runs one read-only `SELECT` in it and in the source's primary,
FND-G18 one Pod that clones the newest bundle. CTL-G08 does the same as FND-G18
in a namespace `ctl-g08-<run>` of its own in the writer region, with one Pod
that clones the newest bundle of every repository, and rebuilds the objects of
those files with `kubectl create --dry-run=server` only: it creates no object
of a locked kind. SEC-G01 and SEC-G02 create a namespace
`sec-etcd-<run>` or `sec-node-<run>` of their own in every region, start one
probe Pod on every control-plane node in it, run a script that only reads
files of the node in each Pod with `kubectl exec`, and delete that namespace
before they end. SEC-G01 also creates one Secret, the canary. SOV-G01 does the
same in a namespace `born-local-<run>`, with one probe Pod on every node, whose
script reads only `/etc/rancher/k3s/registries.yaml`. SOV-G03 does the same in a
namespace `no-outside-<run>`, with probe Pods that pull their image again, and
creates in every region a namespace `no-outside-pull-<run>` with one Pod of an
image whose registry the node's file does not list, waits until its pull fails
and deletes that namespace. SEC-G03 does the same in a
namespace `sec-seal-<run>`, with probe Pods that run as the OpenBao user 100:1000 and mount
only `/var/lib/catalyst/seal`, read-only; it also deletes the Pod `openbao-0` of namespace
`openbao` in every region once, which the StatefulSet starts again, and runs `bao status`
and one token-free `bao write -f` of the root-generation attempt in it with `kubectl exec`.
SEC-G05 writes nothing: it runs one token-free `bao read` of a path no one else reads in
`openbao-0` with `kubectl exec` and reads that Pod's log. NET-G06 creates, in every
region, one dial Pod `pol-dial-<run>-<n>` for each source of
`policy-dials.yaml` in that source's namespace (the namespace `default` for
the rows of today), runs `nc` in it with `kubectl exec`, and deletes the Pods
before it ends; it creates no namespace. NET-G10 creates a namespace
`net-metadata-<run>` of its own in every region, starts two dial Pods in it,
one of them with the label `network.openova.io/metadata-access: "true"`, runs
`nc` in each with `kubectl exec`, and deletes that namespace before it ends. NET-G18
creates a namespace `net-path-<run>` of its own in every region, starts one probe
Pod on the host network of each of two workers in it, runs `ip`, `cat` and `wget` in
each with `kubectl exec`, and deletes that namespace before it ends; it creates no
Service. NET-G17 creates, in every region, a namespace `net-class-<run>` of its
own and a CiliumClusterwideNetworkPolicy of the same name that selects only Pods
of that namespace; in the namespace one NetworkPolicy, two CiliumNetworkPolicies,
four server Pods, two dial Pods and one Pod on the host network of every node. It
runs `nc` and `wget` in its own Pods and `cilium-dbg status` and `hubble observe`
in the Cilium agents with `kubectl exec`, and deletes the policy and the
namespace before it ends; it creates no Service and no DaemonSet. SEC-G07
stores nothing: its `create` calls are server-side dry runs, like the two `apply` runs per object of NET-G15,
which reads `cilium-envoy` logs and sends the corpus `tests/waf/corpus/` to public hosts. SEC-G07 asks
the API server for a token of the service account of the store
`vault-region1` that lives 10 minutes, logs in to OpenBao with it in an
OpenBao server pod with `kubectl exec`, reads two paths with the output
thrown away, and revokes the OpenBao token. Two other
`kubectl exec` calls are made, both on the app's own pods. One is the J2.1
author setup in the WordPress container. The other runs single
read-only `SELECT`s on CNPG instances; `PSQLSelect` refuses anything else. The
suite never runs `kubectl patch`. Gate checks FND-G05 and FND-G09 run
`scripts/check-live-nodeports.sh` and `scripts/check-live-node-encryption.sh`
of the checkout of `--repo-root`. Both only read: the first lists Services and
policies, the second also runs `cilium-dbg status` in every Cilium agent.
CTL-G04 tries to create, in a namespace `ctl-lock-<run>` of its own, a copy of an
object that the intent lock must refuse, and deletes both; `auth can-i` only asks.
CTL-G07 makes one grant through the console API (`POST …/rbac/assign`, tier
`viewer`) for a subject `ctl-g07-<run>` that no user has and an Application of
that name that does not exist, and removes it through the console API
(`DELETE …/admin/user-access/{name}`) before it ends. In every region that
runs pods of Deployment `catalyst-system/catalyst-api` it deletes those pods
with `kubectl delete pod` and waits with `kubectl rollout status` until the
Deployment has replaced them. It changes no object of the Deployment, so the
Deployment carries no restart annotation after it.
INF-G01 makes kured restart one worker node of every region (two when
Keycloak runs on another worker, see below), one region after
the other; kured never restarts a control-plane node. The worker is the one
that runs the registry's front, Service `harbor/harbor`, through which every
node pulls its images after the cutover, when a worker runs it: the check
makes the drain that can leave a region unable to pull. In a region it creates
a namespace `inf-reboot-<run>` of its own and one Pod on each chosen worker.
The Pod creates the file of its node that kured looks for
(`/var/run/reboot-required` with the settings of the kit) and ends. The check
deletes the namespace and from then on only reads the nodes, every Pod of the
region, the DaemonSet of kured and the HelmReleases.
Apart from that it only reads the log of Keycloak and signs in (below).
It reads every Pod of the region at every reading of the nodes, so that each
controller of a Pod the drain moved is timed: from the first reading in which
none of its Pods is on the worker to the first in which it has its Ready Pods
back, at most 180 seconds, about twice the slowest Pod of a healthy drain. A
pull that stalls for minutes fails the check there, long before the time limit
of the node's restart.
When another worker runs the region's Keycloak Pod, `keycloak/keycloak-0`,
the check puts the pending reboot on that worker as well (kured restarts the
two one after the other; the time limit counts one kured round per worker);
when the first worker runs it, one restart covers both. From the first reading
in which that Pod has left its worker until a new one is Ready, the check signs
the owner in at every reading through the public `auth.<fqdn>`, as the
console's SPA does: client `catalyst-ui` with PKCE, brokered by the identity
provider `catalyst-pin` with the run's console session, the code redeemed at the
token endpoint and the session ended again with its refresh token. A sign-in
answered other than 200 fails, and so does a drain in which no sign-in could be
made. The new Pod is followed the same way: when it was placed on a chosen
worker that kured restarts later, it is away once more, and the check signs in
again until the next one is Ready. After the last region it reads the log of `keycloak-0` of every region
(`kubectl logs --timestamps`) until each one's last cluster view (an
`ISPN000094` line, or `ISPN000093` for a merged view) lists the current
Keycloak of every region (the local address of its own `ISPN000079` line),
written within 10 minutes of the last Keycloak Pod a reboot moved being Ready.
Then it forwards a local port to Service `keycloak/keycloak` of each region and
signs in once in each direction with the authorization answered by one
region's Keycloak and the code redeemed at the other's.
It never restarts a node itself. The reboot span of kured is a setting of the
sovereign-admin, at night by default (01:00 to 05:00 in the Sovereign's own
time zone), so the check does not wait for it: when the span is not open for
the whole time limit, it opens a window for its run through the same setting.
It writes `KURED_START_TIME` and `KURED_END_TIME` of the region's variables
document, ConfigMap `flux-system/sovereign-variables`, as the minute of now and
that minute plus 15 minutes, the time limit and one more minute (the minute of
now has begun already), in kured's time zone, and waits at most 15 minutes
until kured runs with that span and every Pod of kured runs it. Kustomization
`bootstrap-kit` substitutes that document into kit slot 04b, whose values are
kured's arguments; nothing applies the document again (the node start-up data
creates it once with `kubectl create`), so the write holds for the run. Before
it writes, the check judges that span with the rule it applies to the
configured span: no upgrade Plan's window overlaps it and each ends at least
30 minutes before it starts. When the span the run needs breaks that rule, it
writes nothing and fails before any node is touched, naming the Plan and its
window. It writes nothing either while Flux applies the document (label
`kustomize.toolkit.fluxcd.io/name`): Flux would undo the change. With the span
it writes, in the same change, a note in the annotation
`catalyst.openova.io/inf-g01-window` of the document: the run, when, the values
before and the values written. After the region's last step, also when a step
failed, it writes the values before back (a key the document did not have is
removed) and removes the note, but only while the document holds exactly the
span it wrote: a document changed during the run is left as it is, and the
step fails, naming both values. Every run starts by looking for the note of an
earlier run in every region. A note is left when a runner is stopped between
the change and the restore; until then kured drains, inside the span, at most
one node at a time, and only a node that asks for a restart. The next run writes
the values before back by the same rule, removes the note, fails its step
`no previous run left its window open` with the earlier run's id and touches no
node.
Its record names the document, the values before, the values written and the
values restored. When it fails after
the Pod ran, its namespace is deleted all the same, and kured still
restarts the worker within its reboot span. The
sentinel file of a node is gone after that node has restarted, so nothing is
left to clean. The check runs only in a run that declares the capability flag
`node-reboot` (`--capabilities`, the input `capabilities` of the workflow
`foundation-gate`); every other run records it SKIP and restarts no node.
INF-G02 creates one MachineRun `catalyst-infra/inf-g02-<run>` of kind `scan`
for ScanPolicy `nodes` in every region and deletes it before it ends. The
operations controller then runs the scan Jobs and writes what a nightly scan
writes: the hardening reports, `Machine.status.sbom` and the files in the
evidence bucket. The check never reads the bucket.
INF-G06 creates a MaintenanceWindow and a PatchPolicy `catalyst-infra/inf-g06-<run>`
in the first region and requests, cancels and approves runs of that policy
through the console API, the approval with a second session minted with the
Sovereign's signer. The approved run patches one machine and, when the machine
requires it, reboots it, so the check is destructive (`destructive: true` in
`docs/ledger/gates.yaml`). It patches only a Machine of `catalyst-infra` that
carries the label `acceptance.openova.io/inf-g06=true`, which the environment's
owner sets on the one machine the check may patch, through a label rule of the
inventory or a tag at the machine's source; the check labels no machine. When no
Machine carries that label the check is skipped with that reason and touches no
machine: it never picks another one. Before it ends it deletes the policy and the
window, then every MachineRun of the policy by its own name; it lists the runs
again, 10 seconds apart, until a list taken after such a wait shows none, at most
5 lists, so a run the controller starts after a list is deleted too.

The model checks and the agent checks work in the Organization `conformance`.
A run in the cloud prepares it once, right before the first of these checks
(`internal/suite/fixture_conformance.go`), in four recorded steps: CONF.1
creates the Organization (plan m, kind internal); CONF.2 waits for the condition
`AgentRuntimeReady` of its object; CONF.3 installs `bp-agents-service-management`
on the model alias `conformance-echo`; CONF.4 waits until the Agents
`conformance-probe`, `correlator`, `investigator` and `scribe` are Ready. The
writes go through the console API. Each step reads first and writes only what is
missing, and the Organization is kept, so a later run changes nothing. The steps
are not judged themselves: when one fails, the checks that need the Organization
fail by their own steps, and the record says there why. On an installation
without the agent platform CONF.2 fails at once with the condition's reason
`NoAgentPlatform`.

BSS-G01 writes through the console API and the storefront, never with
`kubectl`. A sovereign-admin issues one voucher
(`POST /api/v1/org/billing/vouchers/issue`). Then a new customer of
`https://marketplace.<FQDN>/api` signs in with the code that the sign-in
service mails to an address of the gate lane's mailbox, creates one
Organization `g01-<run>`, places one order paid from that voucher and starts
its provisioning, as the checkout page does. At the end of the run the
customer deletes the Organization (`DELETE /api/tenant/orgs/{id}`, which ends
its subscription), the sovereign-admin deletes it through the platform as the
console does (`DELETE /api/v1/organizations/{id}`) and revokes the voucher,
then deletes the same way every Organization that an earlier run of the
journey left (`g01-<tag>` with an owner whose address is this run's with that
tag; one live run gates a Sovereign at a time), and the check waits until no
region holds any of these Organization objects or their namespaces; it fails
naming each one left, with its kind and region.
The mailbox is read over IMAP with `EXAMINE` and `BODY.PEEK`: nothing in it is
changed. With all four of `BSS_GATE_MAILBOX_IMAP` (`host:port`, implicit TLS),
`BSS_GATE_MAILBOX_USER`, `BSS_GATE_MAILBOX_PASSWORD` and
`BSS_GATE_MAILBOX_ADDRESS` (an address that holds `{tag}` once,
`gate+{tag}@example.org`) set, the check reads that mailbox. With none set it
reads the Sovereign's own: it reads the Secret
`platform/stalwart-sovereign-conformance`, which the setup Job of the mail
server (`bp-stalwart-sovereign`, kit slot 95) writes, with the kubeconfig of the
region that holds it, reaches the server's IMAP port through that region's API
server (`kubectl port-forward`), checks the certificate against `mail.<FQDN>`
and signs in `conformance+<run>@<FQDN>`. The password goes into no evidence.
Otherwise the check fails at its first step and sends nothing.

## Gate checks

A gate check is one entry of `docs/ledger/gates.yaml`. Its code is a file
`internal/suite/check_<name>.go` that calls `RegisterCheck` in `init()` and
holds the identifier of the check as a string literal. The contract is in
`internal/suite/registry.go`. The checks run in the order of the manifest,
except that a check that needs `node-reboot` runs before all the others: it
judges every container of a region, and a check before it may leave what it
bought there until the end of the run (BSS-G01 removes its Organization then).

| Flag (variable) | Default | Meaning |
|---|---|---|
| `--manifest` (`ACCEPT_MANIFEST`) | empty | The manifest as JSON: the output of `python3 scripts/acceptance-gate.py export`. Empty: no check runs. |
| `--run-in` (`ACCEPT_RUN_IN`) | `cloud` | `local`, `cloud` or `self`. A check is selected when its entry lists this value in `runs_in`. `self` is a Job inside a Sovereign; see "A run in self" below. |
| `--capabilities` (`ACCEPT_CAPABILITIES`) | empty | Comma list of the capability flags this run declares, for example `multi-region`. `single-region` selects the one-region mode, see "A Sovereign with one region". |
| `--candidate-id` (`ACCEPT_CANDIDATE_ID`) | empty | The candidate this run certifies. Empty: the record certifies nothing. |
| `--repo-root` (`ACCEPT_REPO_ROOT`) | `.` | The checkout of the commit under test. Its `HEAD` is written as `candidate.commit`. |
| `--nodes-requested` (`ACCEPT_NODES_REQUESTED`) | empty | What the deployment request asked for, per region id: `<regionA>=6,<regionB>=6`. Check FND-G03 compares it with the Ready nodes. Empty: FND-G03 fails. A value in another form stops the run with exit code `3`. |
| `--providers-requested` (`ACCEPT_PROVIDERS_REQUESTED`) | empty | The provider the deployment request names, per region id: `<regionA>=huawei,<regionB>=aws`. Step D0.11 compares each region with the provider requested for it and fails on a difference, on a region the value does not name and on a named region the run does not have. Empty: every region must report the provider of region A, so a run of an installation in two clouds must give the value. A value in another form stops the run with exit code `3`. |
| `--hold-hours` (`ACCEPT_HOLD_HOURS`) | empty | The hours of the pause before the parent's release that the deployment request asked for (`releaseAfterHours`), 1 to 24, from the flight that sent it. Check SOV-G02 fails when the pause in the status record is not exactly that, when one is recorded and this is empty, and when this is given and none is recorded. Another value stops the run with exit code `3`. |
| `--api-port-outside` (`ACCEPT_API_PORT_OUTSIDE`) | empty | What a TCP connection to port 6443 of every control-plane address gave from a machine that is in no list of the Sovereign's firewall: `<address>=<outcome>,<address>=<outcome>`, an outcome of `open`, `timeout`, `refused` or `error`. The gate workflow writes it with `scripts/gate-outside-dial.py` on a runner hosted by GitHub. Check NET-G02 (`check_api_port.go`) passes only when every control-plane address is `timeout` there and answers on 6443 from the machine that runs the suite. A control-plane address is the ExternalIP of the region's control-plane node; where the cloud sets none, it is the address the installation records for the region, and a recorded address counts only when port 6443 there serves a certificate of the region's own authority (`outside_address.go`). The gate workflow gets the addresses to dial from the same function: `sovereign-acceptance outside-addresses <region>.json...`. A program of an older commit does not know that command; the workflow then takes the ExternalIP of the control-plane nodes, as before, and its summary says so. Empty: NET-G02 fails. A value in another form stops the run with exit code `3`. |
| `--peer-ports-outside` (`ACCEPT_PEER_PORTS_OUTSIDE`) | empty | What a TCP connection to port 2379 (the embedded etcd) and to port 12379 (the mesh endpoint) of every control-plane address gave from that same machine: `<address>:<port>=<outcome>,...`, an IPv6 address in brackets (`[2001:db8::1]:2379=timeout`), an outcome of `open`, `timeout`, `refused` or `error`. The gate workflow writes it with `scripts/gate-outside-dial.py dial-peer` on a runner hosted by GitHub. Check NET-G01 (`check_peer_ports.go`) passes only when both ports of every control-plane address are `timeout` there, the address answers on 6443 from the machine that runs the suite, and mesh step D0.10 passed. The check never dials 2379 or 12379 itself: the firewall lists the machine that runs the suite, so its dial is no outside dial. The addresses are those of `--api-port-outside`. Empty: NET-G01 fails. A value in another form stops the run with exit code `3`. |
| `--parent-custody` (`ACCEPT_PARENT_CUSTODY`) | empty | A file with the parent's answer of `GET /api/v1/deployments/{id}/custody` for this deployment, read after its hand-over. Check SOV-G08 (`check_parent_silent.go`) reads `deploymentId`, `handoverCompletedAt`, `generatedAt` and `holds.standingLoops` of it: the count of the parent's one list of its standing loops for the Sovereign. Empty: SOV-G08 fails. A file that cannot be read, or is no JSON object, stops the run with exit code `3`. |
| `--previous-deployment-id` (`ACCEPT_PREVIOUS_DEPLOYMENT_ID`) | empty | The deployment whose wipe this fire follows. Check FND-G13 reads it, and the record carries it as `provision.previous_deployment_id`. Give it together with `--previous-wipe-orphans`, or neither: one without the other stops the run with exit code `3`. |
| `--previous-wipe-orphans` (`ACCEPT_PREVIOUS_WIPE_ORPHANS`) | empty | How many resources of that deployment a listing of the cloud account still found after the wipe, a whole number of 0 or more. Check FND-G13 passes on `0`. The record carries it as `provision.previous_wipe_orphans`. Another value stops the run with exit code `3`. |
| `--preflight` (`ACCEPT_PREFLIGHT`) | empty | What the flight checklist counted in the cloud account before this deployment was fired. See "The pre-flight numbers" below. Check FND-G13 reads it, and the record carries it as `provision.preflight`. Empty: FND-G13 fails. A value in another form stops the run with exit code `3`. |
| `--suite-image-digest` (`ACCEPT_SUITE_IMAGE_DIGEST`) | empty | A run in self: the digest of the image that the Job runs, `sha256:` and 64 hexadecimal characters. The record carries it as `suite_image_digest`. Another value stops a run in self with exit code `3`. |
| `--wait-for-release` (`ACCEPT_WAIT_FOR_RELEASE`) | `30` | A run in self: how many minutes step D0.12 waits until every HelmRelease runs the chart version its own spec names. `0` reads them once. |
| `--report-name` (`ACCEPT_REPORT_NAME`) | `conformance` | A run in self: the name of the ClusterPolicyReport that the run writes. |
| `--release` (`ACCEPT_RELEASE`) | empty | A run in self: the release the Sovereign runs, `RELEASE_RUNNING_VERSION` of the ConfigMap `flux-system/sovereign-release`. The report carries it as its label `catalyst.openova.io/release`, and has no such label when it is empty. A value that is not a label value (at most 63 characters, letters and digits at both ends, `-`, `_` and `.` between) stops a run in self with exit code `3`. |

**The list of the cloud keys.** Checks SOV-G20 and SOV-G21 read a file that the
run names in the variable `ACCEPT_CLOUD_KEY_LIST`, because the suite holds no
cloud key:

```json
{"deploymentId": "<the installation under test>",
 "firstKeyId": "<the key the Sovereign was created with>",
 "readings": [{"at": "2027-01-01T10:00:00Z", "signedWith": "<key id>",
               "keys": [{"keyId": "<key id>", "active": true}]}]}
```

The first reading is from before the cutover, and every run adds its own; none is
ever taken out. Both checks refuse a list that names another installation than the one the
run judges, one that does not name the first key, and one in which no reading ever
showed it: its absence would show no end. A key id is not a secret, but the record shows only its last four
characters. For SOV-G20 the run makes a cloud user of its own with one key and
the rights of decision record 0060, creates the Sovereign with
`cloudCredentialShared: false`, and removes the user with the Sovereign. After
the cutover it never signs the list with the first key: each such call is a use,
and the quiet time starts again.

The end of the first key is judged on an environment that stands: at the earliest
eight days after `cloudKey.replacedAt` (the two waits of decision record 0060,
longer where the Sovereign's own settings are). A run before that time records
SOV-G20 as **SKIP**, "not due", with the time from which it is judged; it is
neither passed nor failed. A first key that something else uses, or that has no
mark, is never ended: SOV-G20 is then **SKIP** at any age and says that the key
is kept. Giving the list is how a run says that it proves SOV-G20: without it the
check never passes. It is then **SKIP** with what was not proven, or red when the
Sovereign's own record shows a fault. The check ends no key itself.

The gate run hands the list over by itself, in part one, in part two and in a
whole run. Where it takes the list from depends on the run alone: a flight never
falls back to the list of the standing installation.

| Installation | Where the list lies |
|---|---|
| Fresh, in a flight | The fact `cloud_key_list` of the flight store: begun by the flight with the first reading, before the cutover, and written again by part one and by a whole run with the readings they took |
| Standing, gated by the repository's own runner | The file `/dev/shm/ownci-train/standing/cloud-keys-<env>.json` of the machine that gates it, beside the installation's logins. The end of the flight's gate lays it there, and every run adds its readings. It is in memory: a restart of the machine loses it, and the first reading cannot be taken again |
| Any other run without a flight | The secret `ACCEPTANCE_CLOUD_KEY_LIST` of the environment `gate`: the file in base64, at most 48 KB, which is what such a secret holds |

A flight without a list of its own says so in its summary and goes on without one.
The list grows with every reading. The gate hands it on in files, never as an
argument or a variable, and packs it into the Secret of its Job; a list that is too
long for that Secret (1 MiB, some ten thousand readings) stops the run with a
sentence. A fact of the flight store holds 1 MiB, about 5,000 readings.

No person takes a reading. `scripts/gate-parent-job.sh` takes them, with the key
that the installation uses at that moment: the engine's program
`provider-identity own-key-inspect` asks the cloud, in the engine's own Pod, and
gets the key through a pipe. Only the fields above are kept.

For the first reading the gate sends no key, only the deployment's id. The engine's
program `creation-key-inspect` finds the key in the Pod, where no file holds it
(ADR-0080), compares it with the print that the creation left in the work folder,
and asks the cloud only with the key that fits. A key that is gone, is another one
or cannot be told is named in the summary, and there is no list. The engine keeps a
key it was given only until the installation is ready, so this reading belongs into
the flight.

| Reading | Who takes it | With which key |
|---|---|---|
| The first one, before the cutover | `cloud-key-first`, in the flight, as soon as the installation has its clusters | The one it was created with, from the parent's engine |
| Right before the suite, and every half hour while it runs | The Job on the parent, or `cloud-key-run` in a run without one | The one the first region uses now |

Every run that judges SOV-G21 thus brings the reading of two hours after the
cutover itself: a whole run that comes earlier waits for the rest of the two
hours. Part two of a gate run takes none, because the logins it has are the old
ones, which must be refused: an installation that is judged in two parts proves
both checks in a later run, once it stands. The first key is never asked with
once its replacement is recorded.

A reading that fails is tried three times, then named in the summary with its
reason, and the list stays as it was; a last reading older than an hour is
refused by the checks. A cloud whose pack cannot read its own keys (`ownKey.api:
none` in its profile) is named as not measured, and its key is not looked at.

`gate-parent-job.sh cloud-key-list` refuses a list with any other field, without the id of its
installation, with a key id that is not 8 to 32 capital letters and digits (no
secret half of a key has that form) or with no reading. The run then ends before it judges anything, and nothing of the list is
printed. In a Job on the parent only the container that runs the suite can read
the list. Where a cloud gives no such list, the run says so, names both checks and
goes on, and neither can pass by a comparison it did not make: SOV-G20 ends as
described above, SOV-G21 fails where the key is shared.

**The pre-flight numbers.** The value of `--preflight` is one line:

```
<UTC time>;<kind>=<used>/<allowed>/<left>,<kind>=<used>/<allowed>/<left>,...
```

for example
`2026-11-20T05:55:00Z;servers=1/-/0,volumes=38/400/0,addresses=1/-/0,load_balancers=0/-/0,networks=1/5/0,security_groups=3/-/0,buckets=41/100/0,dns_records=-/-/0`.
The time is when the numbers were read: after the wipe and before the fire.
A kind is a lower-case name and is given once. `used` is how many resources
of the kind the account held, `allowed` how many it may hold, and `left` how
many the wiped deployment left. Each is a whole number of 0 or more, or `-`
when it was not measured. Nothing is ever written that was not measured.

That is the form for a Sovereign on one cloud. For a Sovereign on more than one
cloud every kind names its cloud, and is given once per cloud:

```
<UTC time>;<provider>/<kind>=<used>/<allowed>/<left>,...,dns_records=-/-/<left>
```

`<provider>` is the name that the regions of that cloud report. `dns_records` is
in no cloud and names none in either form; any other mix of the two forms stops
the run. Check FND-G13 judges each cloud alone, adds nothing up, and fails when
the clouds of the value are not exactly those of the record's regions
(`provision.regions[].provider`), also when a Sovereign on two clouds is given
the form for one. Each cloud has an `allowed` number of `networks` and one of
`volumes` or `addresses`.

`scripts/sovereign-lifecycle.sh` writes the value in both forms. The numbers
come from the two tools of the flight checklist:

- `used` and `left` of a kind of the cloud account: the report that
  `scripts/flight-sweep.sh` printed in its last listing before the fire. Its
  list `clouds` holds one report per cloud, with its `provider`. Each entry of
  the list `kinds` of a cloud holds `kind`, `used` and the list `leftovers`;
  `left` is the length of that list. Every kind of the report is given.
- `allowed`: the limit that the pre-flight gate `scripts/prov-preflight.sh`
  printed after the used count in its checks 3c (`networks`), 3d (`volumes`)
  and 3e (`buckets`) for the first cloud of the report, else the `limit` that
  the kind has in the report. A kind whose limit no tool printed gets `-`.
- `dns_records`: `left` is the length of the list `leftovers` of the object
  `dns_records` of the same report: the names of the wiped deployment that the
  authoritative servers of its parent domain still answer. That entry has no
  `used`; `used` and `allowed` are `-`. Check FND-G13 never assumes 0: a run
  without that entry gets `dns_records=-/-/-` and fails.

With `--manifest`, a `run` selects every registered check whose entry is
`expected-fail` or `required`, and runs them after the journeys. An entry that
is selected and has no registered check stops the run before anything runs,
with exit code `2` and no record. A check whose `needs` the run did not
declare is recorded **SKIP** and is not run. When discovery (D0) failed no
check is run; each is recorded **SKIP**. A `required` check that does not
PASS fails the run, except a SKIP for `needs` that were not declared. An
`expected-fail` check never fails the run. `discover` runs no check.

**The two parts of a run.** An installation with a pause before its release is judged in two
runs of the gate (`docs/RUNBOOKS.md` section 0.9). `--part` (`ACCEPT_PART`) names the part, and the
field `part` of an entry says which part judges the check: `one` (also when the field is absent),
`two` or `both`. A check that needs an age belongs to part two without that field (above). Without `--part` every selected check runs and the field changes nothing. Part one
writes a partial record, `<env>-<run>.partial.json`: the record's shape and `"part": "one"`.
`scripts/acceptance-gate.py` refuses it as a record and never counts it. A value of `part` that is none of the three,
and a part two that selects no check, stop the run with exit code `2`.

**A check held in the local pack.** A run in local (`--run-in local`, the job
`conformance-local`) reads `local-pack-expected-fail.txt` of this folder under
`--repo-root` and runs each `required` check named there at `expected-fail`,
printing the check and its reason (`internal/suite/pack_hold.go`). The pack
runs the images the kit pins from main, so a check that proves a change to
such an image passes there only after the merge and the next pin; at
`expected-fail` it may fail or pass without failing the run. A run in cloud or
in self reads no such file. A line without a reason, or naming a check that
is not `required` or does not run in local, stops the run with exit code `2`.

**A run in self.** `run --run-in self` is a Job inside a Sovereign. It needs
`--manifest`, `--suite-image-digest` and `--region-a`, skips the discovery and
the journeys, and reads the cluster of its pod with the pod's ServiceAccount.
Step D0.12 waits until every HelmRelease that is not suspended runs the chart
version its spec names. The run selects the checks that list `self` and are
not destructive, and writes one ClusterPolicyReport (`internal/suite/report.go`)
with one result per check: `pass`, `fail` (required), `warn` (expected-fail),
`skip`; its labels `catalyst.openova.io/result` (the result of the run) and
`catalyst.openova.io/release` (`--release`) are what check FND-G15 reads. The
record's producer is `job` when `ACCEPT_JOB_NAMESPACE`, `ACCEPT_JOB_NAME` and
`ACCEPT_JOB_UID` name the Job. The binary exits `0` when the report was
written, also when a check failed.

The checks of the suite. Checks FND-G01 to FND-G05 and FND-G09 read every
region; a region that cannot be read fails the check. Checks FND-G08 and
FND-G10 to FND-G12 read no cluster: they report steps that the run recorded
before the checks, and a step that is missing fails the check. The two CMP
checks read the first region, the region the API runs in. The two SEC
checks read every control-plane node of every region; a region without a
node labelled `node-role.kubernetes.io/control-plane=true` fails them. A
platform namespace is a namespace without the label `openova.io/organization`.

| Check | File | It fails when |
|---|---|---|
| FND-G01 Candidate identity | `check_candidate.go` | The suite was not built from the candidate commit. A HelmRelease that is not suspended runs another chart version than `clusters/_template/bootstrap-kit/*.yaml` pins for it in the checkout of `--repo-root`. A container of a platform namespace has no image digest; a Pod that has not finished and has a container without one yet (the Pod of a CronJob seconds after it started) is read again every 5 seconds for up to 2 minutes and judged as last read, and one that is gone by then is listed and not judged. One image reference has two digests. In its `self` form, in a run in self, there is no checkout and no candidate: the commit of the suite and the pins are not judged, and a HelmRelease that is not suspended runs another chart version than its own `spec.chart.spec.version` names; a HelmRelease whose spec names no version is not compared. The digest rules are the same. |
| FND-G02 Zero touch | `check_zero_touch.go` | A HelmRelease, or a Deployment or DaemonSet of `catalyst-system`, `cnpg-system` or `kube-system`, has a field manager named `kubectl` or `kubectl-…`. A Deployment, DaemonSet or StatefulSet of those namespaces or of `flux-system` has the annotation `kubectl.kubernetes.io/restartedAt` on its pod template. The clusters are looked at twice: before the journeys (steps `FND-G02.start.*`) and when the checks run. |
| FND-G03 Nodes | `check_nodes.go` | The Ready nodes of a region differ from `--nodes-requested`, in either direction, or the run did not say the number. |
| FND-G04 Releases and pods | `check_releases.go` | A HelmRelease that is not suspended is not `Ready=True`, or is stalled. A container of a platform namespace is in `CrashLoopBackOff`, or has more than 3 restarts (a pod that Succeeded is listed, not judged). |
| FND-G05 No NodePort | `check_nodeport.go` | `scripts/check-live-nodeports.sh --kubeconfig <region>` exits with a code other than `0` for a region, or exits `0` without its line `OK: zero live node ports in owned namespaces across …` (the script exits `0` with a warning when it cannot read the Services). |
| FND-G06 Front doors | `check_front_doors.go` | One of four anonymous `GET /` of a public host does not answer 200, 301, 302, 303, 307 or 308, or its certificate is not publicly trusted. A 404 fails. A redirect is not followed. The hosts are `console`, `api`, `auth`, `gitea`, `harbor`, `bao`, `marketplace` and `pdns` under the name of the Sovereign that step D0.1 recorded. `api` serves only an API and has no page at `/`, so it is asked at `GET /healthz` instead. A host listed as closed must answer 401 or 403; none is listed today. |
| FND-G08 Mesh | `check_mesh.go` | Step D0.10 of the discovery is missing or did not pass. |
| FND-G09 Transit encryption | `check_encryption.go` | `scripts/check-live-node-encryption.sh` with the kubeconfig of every region exits with a code other than `0`. |
| FND-G10 Install and data | `check_journeys.go` | Journey J1 or J2 recorded no step, or one of its steps is not PASS. |
| FND-G11 Planned move | `check_journeys.go` | Journey J3 or J4 recorded no step, or one of its steps is not PASS. |
| FND-G12 Clean delete | `check_journeys.go` | Journey J5 recorded no step, or one of its steps is not PASS. |
| FND-G13 Clean wipe | `check_wipe.go` | Step 1: the run did not get `--previous-deployment-id` and `--previous-wipe-orphans`, the previous deployment is the deployment under test, or the number of orphans is not `0`. Step 2: the run did not get `--preflight`; one of the kinds `servers`, `volumes`, `addresses`, `load_balancers`, `networks`, `security_groups`, `buckets` and `dns_records` has no count of leftovers; a kind has a count of leftovers above `0`; `networks` or `volumes` lacks its used or its allowed count; a kind has more used than allowed; or the numbers were not read before the environment was created (the earliest creation of the namespace `kube-system` in the regions), or that time cannot be read. |
| FND-G15 Self-conformance | `check_self_conformance.go` | The run names no candidate (`--candidate-id`) of the form `<yyyymmdd>T<hhmmss>Z-<7 hex>`. In the first region (the primary region, where the account `catalyst-conformance` of the run in self runs), the ClusterPolicyReport `conformance`, read by its name, is absent, cannot be read (the API server did not answer, the kind is not served yet), is not labelled `app.kubernetes.io/managed-by=catalyst-conformance`, or its label `catalyst.openova.io/release` is not the release of the candidate (`1.<yyyymmdd>.<hhmmss without its leading zeros>`, the version the release train gives the kit of the candidate, which the kit writes as `RELEASE_RUNNING_VERSION` and slot 99 passes as `--release`), read again every 15 seconds for up to 10 minutes. Its label `catalyst.openova.io/result` is not `PASS`, or one of its results is `fail` (a required check failed). |
| FND-G16 Restore: etcd | `check_restore_etcd.go` | In a region: the k3s file `/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml` of the first control-plane node by name is missing or names a folder other than `etcd/<region>/<node>` (or `etcd/<region>`, on a server from before ADR-0071); the folder `etcd/<region>`, with the folders of its servers, holds no scheduled snapshot `etcd-snapshot-<node>-<unix seconds>` (nothing was measured); the drill Pod fetched another object than the newest scheduled snapshot of the listing it printed, or the time in that name is 24 hours ago or more; the snapshot does not restore with `etcdutl snapshot restore` or the restored etcd is not Ready within 15 minutes; a namespace that the region lists and that was created more than a minute before the snapshot is not under `/registry/namespaces/` of the restored store, or none was (nothing to compare); or the namespace `fnd-g16-<run>` is not gone within 10 minutes. Runs in the cloud only. |
| FND-G17 Restore: database | `check_restore_database.go` | No region holds a ScheduledBackup labelled `catalyst.openova.io/role=backup-schedule` in a platform namespace (nothing was measured). For the first one by namespace and name, of the first region that has one: its newest Backup in phase `completed` is missing, started 48 hours ago or more, or started before its Cluster was created; a Cluster of one instance in `fnd-g17-<run>` that recovers that backup (`recoveryTarget.backupID`) with its archived write-ahead log from the Cluster's own object store is not Ready within 20 minutes; the source's primary holds no row of the Cluster's bootstrap database in `pg_database`, or the scratch cluster answers otherwise than the source for that row (oid, name, owner) and the system identifier; or the namespace is not gone within 10 minutes. Runs in the cloud only. |
| FND-G18 Restore: Git | `check_restore_git.go` | No region holds a CronJob labelled `catalyst.openova.io/component=git-bundle` in namespace `gitea` (nothing was measured), or the first one names no image, `BUCKET`, `ENDPOINT` or Secret of its volume `object-storage`. A Pod with that image in `fnd-g18-<run>` does not finish within 15 minutes, or: the bucket holds no bundle under `git/`; the bundle it took is not the newest of the listing it printed; the bundle does not pass `git bundle verify`; the head of the scratch repository that `git clone --mirror` made from it is not the commit in its name `git/<owner>/<repository>/<commit>.bundle`; or the scratch repository was not deleted. The namespace not gone within 10 minutes fails it too. Runs in the cloud only. |
| BSS-G01 Self-service onboarding | `check_bss_onboarding.go` | The run holds no mailbox: neither the gate lane's nor the Sovereign's own (see "What the suite writes"). The storefront lists no plan without a product and with a price, or no deployable application that is not a backing service. The voucher worth twice the cheapest plan is not issued. No sign-in mail reaches the address within 5 minutes, the code is refused, or the customer is a sovereign-admin. The voucher preview shows another credit, or the checkout of that plan with the application of the fewest backing services is not paid from credit. Within 30 minutes no region holds the Organization with `Ready=True`, the ResourceQuota `plan-quota` in its namespace and an HTTPRoute whose host `<application>.<organization>.*` answers 200. A call of the customer's steps was made with the console session. The price document lists the package bought within 5 minutes and the assertion of BSS-G02 then fails; when it does not list it, the evidence `price_list_state` is `not-seen` and the check does not fail. At the end of the run, after the customer's delete, the platform's delete (`DELETE /api/v1/organizations/{id}`; 404 is no failure by itself) and the revocation of the voucher, and the platform's delete of each Organization an earlier run of the journey left, a region still holds one of these Organization objects or its namespace after 10 minutes (a region that serves no kind Organization holds no such object), the reason naming each one left with its region and what each delete answered; or the platform's delete or the revocation answers neither 2xx nor 404. Later checks of the billing area use the Organization of this journey (`onboardedOrg`). |
| CMP-G01 The score moves by push | `check_compliance_push.go` | The scorecard of the Sovereign is empty. No frame of the compliance stream names the seed within 120 seconds. The score of the seed's own subject (`GET …/compliance/resource`, read by its name before the seed and after) does not enter the denominator or does not fail, or the violations do not list it; the whole Sovereign score is not compared, because other resources come and go between two readings. The violations still list the seed 120 seconds after it was deleted. The seed is the Deployment `cmp-bad` with zero replicas in a namespace `cmp-gate-<run>` of its own; the check applies it with `kubectl` and deletes the namespace before it ends. It makes no request on a timer: it reads a route again only after a frame arrived. |
| CMP-G02 The shown mode is the engine's mode | `check_compliance_mode.go` | A policy that `GET /api/v1/sovereigns/{id}/compliance/policies` lists shows another mode than its engine object carries, or has no engine object; or a policy object of the engine in the first region is not listed (CMP-024). The engine object is the `ClusterPolicy` of that name, else the `ValidatingPolicy`, else the `MutatingPolicy`; a name `<namespace>/<name>` is the `Policy` in that namespace, else the `NamespacedValidatingPolicy`, else the `NamespacedMutatingPolicy`. `enforcing` and `enforce` are the engine's enforce; `permissive` and `audit` are its audit. A policy of source `evaluator` without an engine object is not compared. |
| CMP-G03 The model is loaded in every region and agrees with the policies | `check_compliance_model.go` | A region has no `compliancemodels.compliance.openova.io` object `default`, or its model holds no check of source `kyverno`, or a check states no weight and its severity has none. In a region, a validating policy object of the engine (every `ValidatingPolicy`, and every `ClusterPolicy` with a validate rule) has no `kyverno` check of its name in that region's model, or a `kyverno` check has no such object. `GET /api/v1/sovereigns/{id}/compliance/policies` does not list a `kyverno` check of the first region's model with source `kyverno` and the model's weight (the check's weight, or its severity's), or lists a `kyverno` policy with a weight the model does not give. No `kyverno` check of the first region's model has a result in that region's `policyreports` and `clusterpolicyreports`; a check without one is listed as "no subject". |
| CMP-G04 Scores equal their recomputation | `check_compliance_posture.go` | The first region has no `compliancemodels.compliance.openova.io` object `default` with a check and a group, or a check states no weight and its severity has none. The Sovereign posture (`GET /api/v1/sovereigns/{id}/compliance/posture`) names no cluster. Within 120 seconds of the seed of CMP-G01, read only after a frame of the stream, `GET …/compliance/subjects/{cluster}/{namespace}/Deployment/cmp-bad` does not list one finding row per check of the model, lists a check twice or one the model lacks, or its score is not rule 2 over the rows with the model's weights (no row pass, fail or warn is a failure too). The posture of the Sovereign or of the seed's namespace lists an axis the model lacks or twice, or not every axis; an axis of type `checks` has a value other than floor(100 num / den), or one with den 0; or overall is null or not rule 4 over the axis values with the model's group weights. `GET …/findings?result=exempt` lists none, or one in a namespace the model does not exempt for its check. `GET …/subjects`, read page by page, does not list the seed, or lists a subject with score 100 and no pass. The check applies the seed with `kubectl` in a namespace `cmp-gate-<run>` of its own and deletes that namespace before it ends. |
| CMP-G06 No legacy policy object; every policy ready with results | `check_policy_engine.go` | Each region is judged in four steps of its own. A `ClusterPolicy` or a `Policy` of `kyverno.io` exists other than the image verifier `cosign-verified` whose every rule only verifies images. A `ValidatingPolicy` or `MutatingPolicy` (of the cluster or of a namespace) has no `status.conditionStatus.ready` true, the image verifier has no condition `Ready` `True`, the region does not serve `ValidatingPolicy`, or holds none. The `compliancemodels.compliance.openova.io` object `default` cannot be read or holds no check of source `kyverno`; every result of such a check in `policyreports` and `clusterpolicyreports` is `error`; or no such check has a result that is not `error`. A check without a result is listed as "no subject" when its `ValidatingPolicy` exists and as "not installed" when it does not. The region has not exactly one Service `app.kubernetes.io/name=kyverno-admission-controller` with a port `metrics-port`; its metrics, read with `kubectl get --raw` through the API server, hold no sample of `kyverno_info`, or a series of `kyverno_policy_rule_info_total` without a `policy_name` or a value, or a series not 0 for a policy other than the image verifier, or none for the image verifier when it exists. |
| CTL-G04 The lock holds | `check_ctl_lock.go` | The report of a region (`lock_report.go`) cannot be read, or it has no stage. The audit count of a stage is the sum over every API server of the region; it is null unless every one was read, and the report names each server that was not. The only API server of a region is read at the server of its kubeconfig; each one of several is read through a port forward to a Pod on the host network of its node, because one address in front of them would answer for any of them. No stage of the intent lock is at deny. A stage at deny is not at zero: a manager other than Flux owns `spec` of one of its objects, or its audit count is not 0 on every API server of the region: a server that was not read, and a region that lists none, fail the stage. A kind at deny has neither a live object to copy nor a sample in `internal/suite/testdata/`, or in a region that serves it a create of the copy or the sample is not refused by the lock: a schema error is not the lock's refusal, and an object the create admits is deleted. The service account of Deployment `catalyst-system/catalyst-api` may create, update, patch or delete a kind at deny. The report of each region is kept as evidence. |
| CTL-G07 Audit survives a restart | `check_ctl_audit_survives_restart.go` | The grant is not answered with 201 and `created`. `GET /api/v1/sovereigns/{id}/audit/rbac` lists no `rbac-grant-created` event of that grant with an `id`, or its `transport` is not `jetstream:CATALYST_ORG`. No region runs a pod of the API, a pod is not replaced, the rollout does not finish, or the new pods are not there and Ready within the bound of the check (it reads the pods again until they are). After the restart the listing no longer holds the event with that `id`: the audit was kept in the memory of the pod only. The listing is asked at most five times, three seconds apart, and again only after no answer or a 502, 503 or 504. The grant cannot be removed: the `DELETE` is asked again, a bounded number of times, only after no answer or a 502, 503 or 504. The check needs a console session and the deployment identifier. |
| CTL-G08 Git survives the cluster | `check_ctl_rebuild_from_git.go` | Step 1, in the writer region of FND-G18: no ValidatingAdmissionPolicyBinding labelled `catalyst.openova.io/intent-lock-stage` names a resource, one names every resource of a group, or the API server serves none of the resources they name (nothing was measured); every live object of a locked kind is counted by its origin: a Kustomization from a GitRepository (compared), the catalogue, Helm or an owning controller (counted, not compared). Step 2, in `ctl-g08-<run>`: the Pod of FND-G18 restores the newest bundle of every repository under `git/` into a scratch Git store and prints the files of locked kinds under the path of each Kustomization at the head of its branch, tag, name or commit; it fails when the listing fails, no bundle verifies and clones, the log lost lines, or the scratch store was not deleted. A path that holds a kustomization file is built instead: the init container `restore` exports its tree into the shared scratch folder, and the container `build` (`harbor.openova.io/proxy-dockerhub/alpine/k8s:1.31.4`, the image the kit pins for its Jobs, for example `platform/flux/chart/values.yaml`) runs `kubectl kustomize` on it with no network, with the default load restrictor first and then `LoadRestrictionsNone`, and prints only the objects of locked kinds; that output replaces the path's file list. A remote base, a Git reference, `helmCharts` or a path outside the restored tree fails the build, and the failure is a difference that names the path and the build's message. Step 3 rebuilds each object as Flux does (target namespace, postBuild substitution from the inline values and ConfigMaps) with a server dry run as the identity of its Kustomization and compares the digest of its `spec` with the live one. A difference: a live object of no Git origin or not in Git, an object only in Git or in two Kustomizations, another spec, a repository or revision no bundle holds, a bundle that does not verify or is not the commit of its name, and a Kustomization the drill does not rebuild (patches, components, a `.sourceignore`, a Secret in substituteFrom, a semver range). No object compared at all fails it too. An unlabelled object is compared when a Kustomization from Git rebuilds it. A namespace on the closed list the cluster makes (`default`, `kube-system`, `kube-public`, `kube-node-lease`) is no difference, and is compared when Git holds it too. The digest covers `spec`, the `spec.crossplane` keys Git states and the content outside `spec`. The newest record of a Helm release decides. A binding with no resource rules takes the resources of its policy; one from which no resource can be determined is a difference. A GitRepository whose URL host is not the Git server of the bundles is not rebuilt; `main@sha1:<sha>` and `<sha>` are one commit. A kustomization file that does not build is a difference: in the template, `bootstrap-kit-crs` (empty) fails both ways, and 6 of the other 35 paths build only with `LoadRestrictionsNone`. Its entry lists `local` as well, but the local pack has no bundle CronJob, so there it fails as not measured. |
| CTL-G13 Recovery times after a region loss | `check_ctl_region_loss_drill.go` | Reads only and never causes a loss: it judges the newest record that holds a measured loss, from the repository `openova/sovereign-regions` on the Git server of every region (`clusters/<fqdn>/continuum/drills/` of this Sovereign alone), by decision record 0063; a newer drill that measured nothing is named in the evidence and changes nothing. A region, its repository or a record cannot be read, or the recorded times are not in the order of a loss. The survivor's Git accepted commits more than 10 minutes after the last write the lost region confirmed, lost more than 60 seconds of commits, or holds none of the drill's writes. Without a drill that measured a loss the check is SKIP with the reason. The database pair, OpenBao and the name of an Application are SKIP, because the drill does not measure them yet, so the check does not pass before it does. CTL-G10 holds the clauses that need no loss |
| INF-G01 Coordinated reboot | `check_inf_g01.go` | Journey J1 recorded no step, or one of its steps is not PASS, or the run has no console session of the owner, or step D0.1 recorded no `sovereignFQDN`; no node is touched then. In a region: DaemonSet `kube-system/kured` is missing, or carries the install hold of the chart bp-kured (the annotation kured locks in holds a lock of `catalyst-install-hold`, until the hand-over chain releases it), or can run on control-plane nodes (kured never restarts a control-plane node; the chart keeps it off them), or its arguments do not give the period, the lock release delay, the drain timeout, the start, the end and the time zone of the reboot span, or the sentinel file. An upgrade Plan (`plans.upgrade.cattle.io`, in any namespace) has no `spec.window` with `startTime` and `endTime` written as `HH:MM` and a `timeZone`, or its window overlaps the reboot span or ends less than 30 minutes before the span starts; a cluster that does not serve the kind, or has no Plan, passes this rule. The window and the span are compared as times of the day in UTC, each with the offset of its time zone at the time of the check; the days of the window and of the span are not read, and both count as open every day. The region has no node labelled `node-role.kubernetes.io/control-plane=true`, fewer than two worker nodes, no worker node that runs a workload Pod (a Running Pod not of a DaemonSet and not static), a node that is unschedulable or not Ready, or a container, init or main, that waits on an image (reason `ErrImagePull` or `ImagePullBackOff`) before the check starts. The chosen worker is the first by name that runs a Ready endpoint of Service `harbor/harbor`, the registry front through which every node pulls after the cutover (an endpoint of its EndpointSlices whose condition `ready` is true or not set); when no worker runs one, the first by name that runs a workload Pod. The evidence `chosen_by` says which rule chose. For each workload Pod on the worker the check records its controller (the owner reference marked controller; a ReplicaSet of a Deployment counts as the Deployment; a Pod of a Job or without a controller is not judged) and that controller's Ready Pods in the region. When the reboot span is not open for the whole time limit, the check writes a span for its run into `flux-system/sovereign-variables` (`KURED_START_TIME` and `KURED_END_TIME`, from the minute of now for 15 minutes, the time limit and one more minute, in kured's time zone): the document cannot be read or written, or DaemonSet `kube-system/kured` does not run with that span, every Pod updated and ready, within 15 minutes; no node is touched then. The values before are written back after the region's last step, also when a step failed. Just before the Pod is created no HelmRelease is Ready, so their recovery could not be judged. The Pod that creates the sentinel file does not finish within 180 seconds. After that the check reads the nodes and every Pod of the region every 5 seconds, and it fails when a control-plane node shows a new boot identifier; when two nodes are unschedulable in one reading; when a node is unschedulable for longer than drain timeout + lock release delay; when the worker shows a new boot identifier and was never read unschedulable; when a workload Pod that ran on the worker is still on it after its restart (the drain did not move it off); when a controller of a workload Pod that ran on the worker does not have as many Ready Pods as when the worker was chosen within 180 seconds of the first reading in which none of its Pods that ran there is on the worker (gone, being deleted or ended), the reason naming the controller, its images and the seconds, and the evidence `controllers_seconds_back` giving each controller's seconds to be back; or when, at the time limit of period + lock release delay + 15 minutes (50 minutes with the settings of the kit), the worker has not restarted, or a node is unschedulable or not Ready, DaemonSet `kube-system/kured` does not have every Pod ready, a HelmRelease that was Ready just before the Pod was created is not Ready again, a controller of a workload Pod that ran on the worker has fewer Ready Pods than it had when the worker was chosen, or a container, init or main, of a Pod of the region waits on an image, even when every HelmRelease is Ready; the reason names each such controller and container with its image. A reading that fails is no observation. When a worker other than the chosen one runs the Running Pod `keycloak/keycloak-0`, it is chosen as well and the time limit counts one round of kured for each chosen worker. From the first reading in which that Pod is no longer on its worker (gone or being deleted) until a new `keycloak-0` is Ready, a sign-in of the owner through `auth.<fqdn>` (client `catalyst-ui`, identity provider `catalyst-pin`, the run's console session) is answered other than 200, the reason naming the code and the step of the sign-in that answered it, or no sign-in was made in that time; a new `keycloak-0` placed on a chosen worker that kured restarts later is followed the same way. A region is started only when every region before it passed. After the last region: within 10 minutes of the last Keycloak Pod a reboot moved being Ready (of the first reading when none moved), the last cluster view in the log of `keycloak-0` of a region (an `ISPN000094` line, or `ISPN000093` for a merged view, by the time stamp of `kubectl logs --timestamps`) does not list exactly the current Keycloak of every region (each one's last `ISPN000079` local address): a view of one member, a view that names a Pod no longer running, a view written after the bound; or a sign-in whose authorization and broker steps one region's Keycloak answers (a forward to Service `keycloak/keycloak` of that region) and whose code the other region's Keycloak redeems is answered other than 200 in either direction, the reason naming the code and the error (`invalid_grant`: the regions do not share their codes). The check runs only in a run that declares the capability flag `node-reboot`; every other run records it SKIP and touches no node. |
| INF-G02 Node host scans | `check_inf_g02.go` | In a region: ScanPolicy `catalyst-infra/nodes` is missing, or a Node has no Machine of its name in `catalyst-infra` of class `node` and in phase `Active`, so the policy does not select it; no MachineRun is created then. The MachineRun `inf-g02-<run>` that the check creates is refused, or the runs of all regions do not reach a final phase within 30 minutes, or a run ends other than `Succeeded`. For a Node: its target of the run is not `Succeeded`, lists no evidence `catalyst-infra/<node>/<run>/sbom.cdx.json` or names another report than `machine-<node>-hardening`; `Machine.status.sbom` holds another key, a `sha256` that is not 64 lower-case hexadecimal digits, or a collection time that is missing or not in RFC 3339 form; PolicyReport `catalyst-infra/machine-<node>-hardening` is missing, has no result, holds only the row `no-profile-for-release` (the baseline has no profile for the release of the node, so no hardening rule was checked), or has a result whose `runName` is another run. The bill of materials is judged by the key and checksum in `Machine.status.sbom`, read through the Kubernetes API; the runner refuses to upload a file that is not CycloneDX. |
| INF-G06 Patch with a human gate | `check_inf_g06.go` | In the first region: one or more Machines of `catalyst-infra` carry the gate's label `acceptance.openova.io/inf-g06=true` but none is fit to patch (not of class `virtual-machine`, not `Active`, no primary address, or condition `Quarantined` True); the step names each and why. With no Machine of that label the check is SKIP with that reason and touches no machine. The MaintenanceWindow or the PatchPolicy `inf-g06-<run>` cannot be created. The first run is not answered 201 within 2 minutes, does not need an approval, has one, or its window is not open; its cancellation is not answered 200 with `cancelRequested`, or it does not end `Cancelled` or has a target `Succeeded`. The second run is not answered 201, the controller does not hold it at `AwaitingApproval`, or the requester's own approval is not refused 403 `self-approval`. The approval of a second person, with a session minted with the Sovereign's signer, is not answered 200 `approved`. Within 15 minutes the run does not end `Succeeded` with its target `Succeeded`, the Machine's `status.patch` does not name it as the last run, or a reboot is still pending. The policy, the window or a run of the policy cannot be deleted, or a run of the policy is still listed by the fifth list, 10 seconds apart. |
| NET-G06 Default deny | `check_policy_dials.go` | In a region, a row of `policy-dials.yaml` does not give what it expects. Each row is dialed with busybox `nc` (TCP, 3 seconds) from a Pod in its `from.namespace` with its `from.labels`, to `<service>.<namespace>.svc.cluster.local` or an IP address, on its port: `allow` passes when the connection is made, `deny` when the dial times out. A `deny` row to a Service also needs a ready endpoint of that Service (its EndpointSlices), or it fails, because nothing listens. A refused connection fails both. The Pod first dials the cluster DNS service on TCP port 53; when that does not connect, the row fails, because nothing was measured. The table cannot be read, or a dial Pod is not Ready within 180 seconds. |
| NET-G10 Instance metadata blocked | `check_metadata_blocked.go` | In a region, a dial Pod without the label `network.openova.io/metadata-access` connects to `169.254.169.254` on TCP port 80, or is refused there, instead of timing out; or a dial Pod with that label set to `"true"` does not connect there, because then nothing answers at the address and a timeout proves nothing. Both Pods are on the Pod network in a namespace `net-metadata-<run>` of the check's own and dial with busybox `nc` (TCP, 3 seconds), each after a dial of the cluster DNS service on TCP port 53 that must connect, or its step fails. A dial Pod is not Ready within 180 seconds. |
| NET-G15 Firewall proof | `check_waf.go` | No region holds a WebApplicationFirewall object (`webapplicationfirewalls.compose.openova.io`), or none serves the kind: one step fails with the name "no web application firewall in the path". For an object: its Gateway (`spec.gatewayRef.name`, in the namespace of the object) has no listener, or no HTTPRoute whose parentRefs name it gives a host name without a wildcard. WAF-1: a GET of `https://<host>/` does not answer 200 or a redirect. WAF-2: a request of the corpus `tests/waf/corpus/` to a host in mode `block` (its entry of `spec.hostOverrides`, else `spec.mode`) does not answer 403; an exclusion that lets one through fails it too. WAF-3: a corpus request to a host in mode `detect` answers 403, or no line in the logs of the `cilium-envoy` Pods of all regions holds `Coraza` and the query argument `net-g15=<run>-<host>-<entry>-` that marks the request; an implementation other than `coraza` has no log reader yet. A request that gets no answer fails, and the other requests to its host are not sent. A mode that no host is in measured nothing and fails its step. WAF-4: a TCP dial (5 seconds) connects to an ExternalIP of a Node, or to the address the installation records for a control plane whose Node states none, on a listener port of the Gateway, or on 80 or 443 for implementation `native`, or to an address that a host resolves to on a listener port other than 80 and 443; with implementation `coraza` a listener of the Gateway is on 80 or 443; or there was no address to dial. Silence counts as closed only when the network policy of the gate's Job admits the port and a control port accepts a connection at the same address from the same place (6443 at a Node, 443 at an entry address); else the address is "not judged" and the step fails (`closed_ports.go`; NET-G13 judges its silent ports the same way). WAF-5: a server-side dry-run update of the object with one more exclusion that expired yesterday is accepted, or the same with tomorrow is refused. WAF-6, for implementation `coraza` (`waf_nodes.go`): an edge node (label `catalyst.openova.io/node-role=edge`) of the region is not `Running`. An attack for a host in mode `block` goes through a port-forward to the node's own `cilium-envoy` Pod, on `n*ln(1000n)` new connections for `n` processors, and each must answer 403; another answer is `NotRunning`, two connections without an answer are `NoAnswer`. The step names each node with its state and what happens to its traffic. A log is read only for a node found so, to name the cause. WAF-7, for implementation `coraza` (`check_waf_nodes.go`), asks every node labelled `catalyst.openova.io/node-role=edge` by itself, through a `kubectl port-forward` to the front's HTTPS port at its `cilium-envoy` Pod: a public host does not answer a GET of `/` with 200 or a redirect there; a corpus request does not answer 403 in mode `block`, or answers 403 or is not in that Pod's log in mode `detect`; a request for another host than the TLS name does not answer 421; or the region has no such node, or one has no running Pod. |
| NET-G17 Conformance profile of the class | `check_cluster_class.go` | The class file of the regions, `platform/cluster-classes/reference-k3s-cilium.yaml` of the checkout of `--repo-root` (the regions run the Sovereign's control plane, which only a class with `mayHostControlPlane: true` may), breaks `platform/cluster-classes/schema.json`, declares `mayHostControlPlane: false`, or declares a flag `true` that the suite has no probe for. In a region: a node does not run the class's distribution (`k3s`: a kubelet version with `+k3s`); a probe Pod is not Ready within 180 seconds; the probe of a flag the class declares `true` fails (the table of `platform/cluster-classes/README.md`); or two Pods that are not on the host network and have not finished share an address. A flag declared `false` is not probed and is named in the evidence of step 1 as `not_applicable`. With a workload region the same is judged there against the class file of `--workload-class`, which may declare `mayHostControlPlane: false`; the distribution `cce-standard-vpc` is a kubelet version of the form `v1.32.9-r20`. |
| NET-G18 Full-size transfers between workers | `check_network_full_size.go` | A region has fewer than two workers (Ready, schedulable, without the label `node-role.kubernetes.io/control-plane`): not measured. A probe Pod on the host network of one of the first two workers by name is not Ready within 180 seconds. On a worker, the MTU of `cilium_host` (`/sys/class/net`) differs from the MTU of the interface that holds the node's InternalIP; in a region whose own entry of the network registry (ConfigMap `sovereign-network-registry`) has a `siteTunnel`, it differs from the MTU of that tunnel, or the interface carries less than the tunnel. A worker's `wget` of `http://<InternalIP>:9965/metrics` (the Hubble metrics listener of the other worker of its region, or of the first worker of another region from the first worker of its own) under `timeout 5` does not exit 0 with at least 16384 bytes. Before each such GET the same GET of the control-plane node of the destination's region must pass, else the pair fails as not measured. Runs in the cloud only: the local pack has at most one worker per region. |
| SEC-G01 etcd at rest | `check_sec_etcd.go` | On a control-plane node the value of the canary is in the clear in the etcd file `/var/lib/rancher/k3s/server/db/etcd/member/snap/db` or in a write-ahead log file beside it, or a record of the canary in the etcd file does not hold `k8s:enc:secretbox:v1:`. The canary is the Secret `etcd-canary` with a random value that the check creates in its namespace. A node whose files hold no record of the canary fails: nothing was measured. A probe Pod on each node reads the files (`sec_probe.go`). |
| SEC-G02 Node hygiene | `check_sec_node.go` | On a control-plane node the part after `::server:` of `/var/lib/rancher/k3s/server/token` is 64 lower-case hexadecimal characters, the form of a token derived from identifiers; `/etc/rancher/k3s/k3s.yaml` is missing or its mode is not 600; or a file `/var/lib/catalyst/*-secret.yaml` or `/var/lib/catalyst/flux-bootstrap.yaml` remains. The probe prints the class of the token, never the token. |
| SEC-G03 OpenBao seal | `check_sec_seal.go` | On a control-plane node there is no key file `/var/lib/catalyst/seal/openbao-seal-*.key`, or one does not have mode 400, owner `100:1000` and 32 bytes (a probe Pod as user 100:1000 reads it, `sec_probe.go`; whether the directory is a mount of its own is recorded). In a region, one of the four Secrets of the old init flow (unseal keys, `openbao-root-token`, `openbao-init-trace`, `openbao-recovery-seed`; `secSealSecrets`) exists in namespace `openbao`, or a Job other than those of the CronJobs `openbao-backup`, `openbao-restore-drill` and `openbao-listener-ca`, the install hook `openbao-listener-ca`, and the function tests `openbao-function-test` and `secrets-store-csi-function-test` with the label, account, container and volumes their charts render (`secFunctionTests`); `bao status` in `openbao-0` (every `bao` command names the TLS listener `https://127.0.0.1:8202`, which every listener stage has) reports a seal of type `shamir`, sealed or not initialised; a token-free `PUT` of the root-generation attempt in that Pod is not refused with a 4xx answer; or after `delete pod openbao-0` the new Pod is not Ready and unsealed within 60 seconds. |
| SEC-G04 OpenBao system paths closed | `check_sec_route.go` | One of four anonymous `GET` of `https://bao.<FQDN>/v1/sys/seal-status` does not answer 200 with a JSON body that holds the boolean `sealed`. One of four anonymous `GET` of one of the 15 system path prefixes that `platform/openbao/chart/templates/httproute.yaml` closes, or of `/v1/sys/generate-root/attempt`, does not answer 302 with the Location `https://bao.<FQDN>/ui/` (the port 443 may be written). A redirect is not followed. `<FQDN>` is the `sovereignFQDN` of step D0.1. |
| SEC-G05 OpenBao audit device | `check_sec_seal.go` | In a region, ConfigMap `openbao-seal-config` declares no file audit device `stdout/` writing to `stdout`, or the server does not load it; or a token-free `bao read` of `secret/data/sec-g05-<run>` in `openbao-0` is not refused with 403, or the log of `openbao-0` of the last 60 seconds holds no audit response of that path. The evidence holds the request identifier of the line. Listing the audit devices needs a token with `sudo`; the workflow `test-bp-openbao-fresh-prov` lists `stdout/` with a test-only token. |
| SEC-G06 Keycloak client secrets not computable | `check_sec_differ.go` | No region holds a realm import of bp-keycloak (a ConfigMap of namespace `keycloak` whose data value is a JSON realm), none is named `<release>-sovereign-realm-config`, or the imports hold only placeholders and one of them is not the file of a secret the secrets library generates (`$(file:UTF-8:/var/run/secrets/openova/<name>)`): nothing was measured. In a region, the secret of a client or the `clientSecret` of an identity provider equals the SHA-256 of `<release>\|keycloak\|<form>` for the form `tier1-sso\|<client>`, `tier2-sso\|<client>`, `catalyst-api-server-sa`, `catalyst-pin-broker` or `tenant-broker\|<org>`: it is derived from a fixed seed, not generated. The evidence holds the first 16 hexadecimal characters of the SHA-256 of each secret, never the secret. |
| SEC-G07 External Secrets scope | `check_sec_scope.go` | In a region, a server-side dry run of an ExternalSecret in namespace `default` with the remote key `sso/sec-g07-probe`, or in namespace `gitea` with the key `catalyst/tofu-phase0-archive`, is not refused by the admission rule `external-secret-remote-key-scope`; one in `gitea` with the key `sso/sec-g07-probe` is refused; an ExternalSecret or PushSecret, those of an Organization included, would be refused on the next change of its spec, or there is none to replay; or a token of the service account of the store `vault-region1`, logged in to OpenBao in a server pod, reads `<kv>/data/catalyst/tofu-phase0-archive` or a path below it without a 403, or gets a 403 or an error on `<kv>/data/sso/sec-g07-probe`. |
| SEC-G08 Injection negative | `check_sec_inject.go` | In a region, a canary born in OpenBao at `mounted/data/<namespace>/sa/sec-g08-reader/canary/e1` by role `eso-ns` is not in the file a Pod of `sec-g08-reader` mounts through the Secrets Store CSI driver (provider `openbao`, role `workload`, audience `openbao`); a Secret object of the region holds the canary in a data value, or no Secret is listed; `kubectl auth can-i create secrets` as `kube-system/secrets-store-csi-driver` does not print `no`; or a token of `sec-g08-other` logged in with role `workload` gets no 403 on the canary path, or one of `sec-g08-reader` cannot read it. Runs in the cloud only: the local pack leaves bp-openbao out, and with it slot 15b, which depends on it. |
| SEC-G11 Secret census | `check_sec_census.go` | In a region, more Secrets of the platform namespaces match no entry of `scripts/secret-guard-baselines/secret-object-register.yaml` than its `allowedUnmatched`, or no Secret was judged. The rule is `scripts/check-secret-object-register.sh --census` of the checkout of `--repo-root`: it does not judge the types `kubernetes.io/service-account-token`, `helm.sh/release.v1` and `bootstrap.kubernetes.io/token`, and a Secret is matched when an entry has its namespace (or `*`) and a `name` pattern that matches the whole name. The check reads the namespace, name and type of each Secret, never a value. The evidence names the unmatched Secrets and the class U and T entries past their `reviewBy`. |
| SOV-G08 Parent silent | `check_parent_silent.go` | Step 1: the run did not get `--parent-custody`; the report is of another deployment, names no `handoverCompletedAt`, was generated before it, has no `holds.standingLoops`, or counts a standing loop. Then, per region: the run is less than 40 minutes after the hand-over; the region has no Deployment `catalyst-api` in `catalyst-system` and no other region of the run has one (with one elsewhere it passes and says so: the kit runs the API in the first region alone); the log of `deploy/catalyst-api` in `catalyst-system` cannot be read, holds no access-log line from 30 minutes after the hand-over on (the end of the hand-over exports), covers less than 10 minutes from there, holds a call that came while the parent's key could not be read (line `hand-over call refused` with `parent-key-unavailable`: whose it was is not known), or holds a call that carried the parent's valid signature, whatever its answer (line `signed call of the parent`; a parent with a renewed signing key or an expired token counts as nobody; the routes: `/api/v1/internal/deployments/import`, `/api/v1/internal/jobs/import`, `/api/v1/handover/tofu-archive`, `/api/v1/sovereign/secondary-kubeconfig`). |
| SOV-G13 Credential rotation | `check_credential_rotation.go` | The first region has no CronJob `catalyst/credential-rotation` with a schedule that runs `rotate-credential`, or another region has it. The Job the check makes from it fails. `rotation.lastError` in the ConfigMap `catalyst/self-sovereign-cutover-status` is not empty. On a pack whose key can replace itself, with a key that is not shared: within 90 minutes `cloudKey.replacedAt` is not recorded, or `cloudKey.fingerprints` name the old key as the one in use. On every other Sovereign: `cloudKey.notice` is missing, or names no reason or no pack. |
| SOV-G14 Offline bundle | `check_offline_bundle.go` | In a region: the CronJob `flux-system/release-sync` cannot be read or has no container `release-sync`; the ConfigMap `sovereign-release` names no `RELEASE_RUNNING_VERSION`; or the Pod `sov-g14-offline-bundle`, built from the pod template of that CronJob, does not succeed: its init container `bundle-make` writes the running release from the region's registry into a bundle file, `bundle-load` verifies the bundle, signed by the release key, and loads it (every artifact is already there, so nothing changes), both with the CronJob's own `RELEASE_CAPABILITIES`, because the region holds no image of a capability that is off, and `release-sync` runs with `ORIGIN_REGISTRY_HOST` empty and `RELEASE_AUTO` false. A container that ends with an exit code other than 0 is named with the end of its log. The log of `release-sync` refuses, or does not say that the running release, which an offline bundle loaded, is the release this Sovereign runs (a line of the origin or of another release does not count). `bundle-make` and `bundle-load` keep their `TMPDIR` on a 32Gi volume of its own and the bundle file on a 16Gi volume. The last step of each region deletes the Pod. |
| SOV-G20 The Sovereign replaces its own cloud key | `check_own_key_replacement.go` | Without `ACCEPT_CLOUD_KEY_LIST` it never passes: it is SKIP, or red for a fault the record alone shows. `cloudKey.replacedAt` is missing, or the key in use after the replacement is not marked `cloudKey.shared` `false`. A control-plane node of a region is not on the key pair its etcd snapshots ask for. The first key was switched off less than `CLOUD_KEY_QUIET_HOURS` after `replacedAt`, or deleted less than `CLOUD_KEY_DISABLED_DAYS` after that (never less than 24 hours and 7 days). The last reading of `ACCEPT_CLOUD_KEY_LIST` is older than an hour, or a reading after `replacedAt` was signed with the first key. The list and the record disagree on the first key. Once both waits are over (the eighth day): the first key is still switched on, or without a list no switch-off is recorded, a notice stands, or 48 hours later the key is still listed. Before that a run without a fault is SKIP, "not due". A first key that is shared or has no mark is SKIP, "kept", and red when it was switched off or deleted. |
| SOV-G21 A shared cloud key is kept | `check_shared_key_kept.go` | Where `cloudKey.shared` is not `false`: the cutover is not complete; `ACCEPT_CLOUD_KEY_LIST` has no reading from before its end, or none of this run at least two hours after it; or a reading has another number of keys, another key or another state than the first one. |

FND-G02 also asserts that the deployment record shows no retry call. The
suite has no source for that yet, so the step is recorded **SKIP** and the
check cannot PASS.

## The record, the UAT gate and the gate manifest

`--record` writes `docs/ledger/acceptance/<env>-<run_id>.json` (schema
`openova.io/acceptance-sovereign/v2`). The record holds the run id, env,
timestamps, subject (org, env, regions, app, FQDN, blueprint, delivered
images), per-journey results and every step with its evidence values.
Version 2 adds where the run ran (`run_in`), the capability flags it declared,
the candidate, who produced the record (a workflow run, or `manual`), and one
result per selected gate check (`checks`). Check FND-G01 adds `artifacts`:
the chart version of every HelmRelease and the digest of every image of the
platform namespaces, per region. A record gets them only when every region
was read; without them it is never half of a pair. A run in the cloud
always writes the object `provision`, measured in step D0.11; the rules for
each field are in `internal/suite/provision.go`. It is `fresh` only when the
run names a candidate, the environment was created after that candidate was
cut, and check FND-G02 passed at the start and at the end in every region, so
an environment that was updated in place is never fresh. The two flags of a
wipe add `previous_deployment_id` and `previous_wipe_orphans`, and
`--preflight` adds the object `preflight`: the time the numbers were read
(`measured_at`) and one entry per kind (`kind`, and `used`, `allowed` and
`leftovers` where they were measured). A run that is not in the cloud writes
only these three, and only when it is given them.

- **UAT.** A function-clause row, as listed in
  `docs/ledger/uat-function-rows.csv`, turns ✅ only if its evidence cites
  `acceptance:<run_id>`. The cited record must be for the env in the ledger
  header, must be a `run`, and must PASS every journey that row needs. This is
  enforced by `scripts/check-function-rows-cite-acceptance.py`, which runs in
  the `uat-walk-respects-scheduler` workflow and has no bypass.
  `scripts/uat-confidence.py --observe` stamps each observation's
  `evidence_class` (`function`/`state`/`presence`). A function row's PASS that
  does not rest on `function` evidence is scored as NOTRUN.
- **Gate.** The gate has no mode and no override, and no job of
  `catalyst-build.yaml` waits for it. It is the manifest
  `docs/ledger/gates.yaml` and the tool `scripts/acceptance-gate.py`. The
  manifest holds one entry per check, in state `not-built`, `expected-fail`
  or `required`. A check moves forward only. Each check also declares its
  kind of proof: `fresh` for a check about installing, handing over or
  wiping, and `running` for every other check. The commands of the tool:
  - `validate --base <ref> --body-file <file>` checks the manifest against
    the manifest at `<ref>`. It refuses a backward move, and a move to
    `required` by a package other than the one the entry names. The workflow
    `gate-manifest` runs it on every pull request.
  - `verdict [--check <id>] [--json]` applies the pass rule to the records in
    `docs/ledger/acceptance/` and prints one line per check. A check that
    runs in the cloud is judged on the newest valid pair: the newest two
    counting records that are of one candidate, ran one after the other and
    agree on chart versions and image digests. It is green when the pair's
    newer record is no older than the manifest's `max_age_days`, the check
    passed in each record of the pair in which it applied, and no counting
    record newer than the pair failed it where it applied. The first record
    of a newly delivered candidate therefore does not take the verdict away
    while it waits for its second run: where the check passes in it, it
    changes nothing until its candidate has a pair; where the check fails in
    it, the check is not green and that record is named. For a `running`
    check the records may be of one Sovereign that was updated in place. For
    a `fresh` check only records of fresh installations count, and the two
    of the pair must be of different deployments. A version 1 record never
    counts. A check that is not green is printed with the pass rule that
    failed. With `--check` the exit code is 0 only if that check is green.
  - `validate-record <file>` checks a version 2 record against the schema.
  - `export` prints the manifest as JSON.
  - `sovereign-acceptance record-complete --manifest <gates.json> <record.json>`
    is the Go half of the judgement: a record with the result `PASS` names every
    required check that its run owes. In `cloud` that is each required check that
    lists `cloud`, whichever program proves it; in `local` and `self` it is what
    the suite itself runs there. Exit code `0`: complete, or the result is not
    `PASS`; `1`: one line for each missing check; `2`: it could not be judged. The
    workflows of the gate and of the local pack run it after `validate-record`.
  - `--self-test` proves that each rule can fail.

## Layout

```
cmd/sovereign-acceptance   run | discover | mint-session | record-complete
cmd/pack-restart           restart: drains, restarts and judges a worker of the conformance pack, then
                           restarts catalyst-api and reruns CMP-G01..G04 (scripts/local-pack.sh restart)
internal/api               console HTTP client (cookie auth, read-only mode)
internal/kube              kubectl wrapper: get, exec, SELECT-only psql
internal/retry             which failed reads are retried, and the bound (the discovery only)
internal/session           RS256 session mint (stdlib)
internal/suite             discovery, journeys, record; match.go = pure decision helpers (unit-tested to FAIL);
                           registry.go = the gate checks: contract, registry, selection, results
                           check_<name>.go = one gate check each
                           part_two*.go, owner_signin.go, old_login.go, record_join.go = part two of a run
                           parent_access*.go = the installation's report about its parent's access
internal/storefront        signed-out storefront calls; mailbox_signin.go = the read-only mailbox of the owner's code
internal/wordpress         installer form, REST writes, anonymous reads, unique PNG
```

Stdlib only, Go 1.23. Unit tests: `cd tests/acceptance/sovereign && go test ./...`. They also fail on a Go file
of this folder that `gofmt -l .` would list (`internal/suite/format_test.go`).
With the race detector, in the parts the check round runs: `scripts/acceptance-race.sh <part> 4`.
