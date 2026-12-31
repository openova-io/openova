# ADR-0060 — The cutover ends without an act of the owner, and the Sovereign replaces its cloud key by itself afterwards

Status: Accepted
Date: 2026-12-28
Supersedes: ADR-0017 in part: in decision 9, for a pack that cannot mint an identity, that the owner supplies a second cloud key before the hand-over can end. The one identity per Sovereign, its place in the Sovereign's secret store and its rotation stay in force. ADR-0036 stays in force whole, B3 included.

At its acceptance package A is built (decisions 1 and 2 with the mark of decision 4), except the parent's route that frees a key after a decommission, which is a later row. Packages B and C are not built. Statements about the clouds name the page they were read on; a statement marked *inferred* was not read or measured.

## Context

- No shipped provider pack can mint a cloud identity, so every Sovereign runs in `CLOUD_CREDENTIAL_MODE` `supplied`. In that mode the cutover stops twice for a person: `ownership-pivot` waits until the owner enters a second cloud key, and `parent-release` waits until the owner deletes the first one in the cloud's console.
- The owner already gave a key when the Sovereign was created. Asking again in the middle of an automatic chain breaks the zero-touch hand-over, and the Sovereign stays attached to its parent until somebody answers.
- The reason for the two acts is real: the parent has known the first key. That is a reason to replace the key, not to hold the cutover.
- Some Sovereigns are created with a key that other installations use too. Ending such a key stops all of them.

What the clouds allow, for the identity that owns the key:

| Pack | Make and end a key of its own | Limit | Right needed | Proof | Console opened signed in |
|---|---|---|---|---|---|
| `aws` | Yes: `CreateAccessKey`, `UpdateAccessKey` (`Inactive` can be undone), `DeleteAccessKey`; without `UserName` they act on the signing user (IAM API Reference, the page of each action) | Two per user; an inactive key counts (IAM User Guide, "Manage access keys for IAM users" and "How IAM users can manage their own access keys") | `iam:CreateAccessKey`, `iam:UpdateAccessKey`, `iam:DeleteAccessKey`, `iam:ListAccessKeys`, `iam:GetAccessKeyLastUsed` and `iam:GetUser` on the user itself (IAM User Guide, "Permissions required to manage access keys") | `GetCallerIdentity` needs no permission (STS API Reference). That it refuses an inactive or deleted key with `InvalidClientTokenId` is *inferred* | Yes, by SAML or a custom broker, once the account trusts the identity provider (IAM User Guide, "Enable custom identity broker access to the AWS console") |
| `huawei` | Not settled on the cloud this pack was measured on. A spike found no identity route at its API gateway (`docs/ledger/plan/spikes/SOV-070.md`); a later read found that its public identity address answers the reads of the caller's own user and of its access keys. Whether that address also makes and ends a key is the first thing package B measures (its part B0), with a key that is not shared; the pack says `none` until that measurement says otherwise. The address is the setting `CLOUD_AUTH_URL`, which the pack fills from its variable `cloud_auth_url` (the installation document's `spec.api.authURL`). The vendor's public cloud has `POST` and `DELETE /v3.0/OS-CREDENTIAL/credentials` (IAM API Reference, "Creating a Permanent Access Key") | Two (My Credentials User Guide, "Access Keys"; public cloud) | None for a user's own key (public cloud) | One read call signed with the key: accepted, or 401 `APIGW.0301` | On the public cloud by SAML or OIDC; a federated virtual user cannot hold a permanent key. Not known for the measured cloud |
| `hetzner` | No API found; a token is generated in the console of the project (Hetzner Docs, "Generating an API token"). That none exists is *inferred*: the API reference could not be read | Not stated | Not applicable | One read call: 200 or 401 | None found (*inferred*) |

So the Sovereign can replace its key by itself on `aws`. On `huawei` the measurement named above decides it. On `hetzner` it needs a person.

## Decision

### 1. No step of the cutover waits for the owner

`ownership-pivot` takes the key the Sovereign was created with (the first key) as the Sovereign's own key. When `secret/catalyst/cloud/<provider>/sovereign` holds no value, the step writes the first key there with `origin: creation`, probes it, and goes on to the state push and the plan gate as before.

A whole key that is already there is probed:

- **The cloud accepts it.** It is kept, whether or not it equals the first key.
- **The cloud refuses it.** The step moves it to `sovereign-set-aside`, sets the notice `new-key-refused`, takes the first key and goes on. It does not go to `sovereign-next`: a key there waits to be taken, and this one was refused. A cloud that does not answer has refused nothing: that is a transient failure and is repeated.
- **The cloud refuses the first key too.** Only then is it a failed step, with the cloud's answer. The step writes `ownerKeyRequest`, which names the pack and the fields of the key. While it stands the route for a new key is open, and because this step itself has failed the cutover card shows the form; a key entered there is tried first, and entering it starts the step again.
- **The cloud refuses the key later**, after the plan and before the parent has erased its copies. `credential-revoke` fails and writes the same request. While it stands the engine runs `ownership-pivot` again before `parent-release`, also when that step has ended well: it takes a key that works, or fails itself. Only then does the card show the form; until that run the route is open and the card shows none. The plan is made again for the key that was taken, because the status holds the fingerprint of the key it was made with. So a cutover whose key dies always has a way on, and the parent erases nothing before a plan passed with the key in use: `parent-release` compares the key with that fingerprint and fails with the same request when they differ. A plan of an older release left no fingerprint and is taken as it is.

The key of each further cloud goes the same way in the plan of that cloud: its own pack probes it, the key of its creation takes the place of a refused one, and the request names that pack.

No other state of the cutover depends on the two keys being equal or different:

- *Equal keys.* `credential-revoke` moves no driver and revokes nothing: it proves that the cloud accepts the key and that every bring-up Secret holds it.
- *Different keys, both accepted* (a Sovereign whose owner entered a second key before this record). `credential-revoke` moves no driver either, asks for no refusal and ends nothing. It accepts a bring-up Secret that holds either of the two keys and records `cloudKey.state: replacing`. Decision 3 goes on from its step 6 after the cutover, as for any key the owner entered (decision 5), so no node has to be emptied while the cutover runs.

`CLOUD_CREDENTIAL_MODE` keeps its two values. `supplied` now means: the key given at creation, taken over by the Sovereign. A third value would be refused by every reader of an older image, and Sovereigns that already carry `supplied` must stop waiting too. `minted` is unchanged.

### 2. The parent erases every copy, and proves it

`parent-release` calls the finalise route as before. The parent purges the working directory with its state and variables files, the kubeconfigs, the peer tokens, the other files (the first-boot log among them), the cached clients and snapshots, the job records, the credentials in memory and on the record, and the release token. It then scans every place again, and the custody report must show each one empty.

- **Every working directory of the id.** A Sovereign on two clouds has one working directory for each cloud's group, each with a state and that cloud's key. Scan and purge cover every directory that belongs to the id, and the report is empty only when all of them are. Before the Sovereign calls the route it checks that its own custody bundle holds the state file of every group; if one is missing the call is not made. It names each state of a further group with its serial and lineage in the query parameter `heldState`, and the parent erases nothing (409 `state-not-held`) unless every state it has of a further group is named there, with the same lineage and a serial that is not lower. The bundle is kept, and its deletion stays recorded as owed, until the state of the second cloud has been pushed too, because until then it is the only copy. Until then `sovereign-ops decommission` refuses to destroy anything while a further cloud is not proven destroyed: the decommission ends the secret store, and the bundle with it. Proven means a state file of that cloud with a lineage and without a resource; the command does not compare it with the bundle, the runbook asks the person to. When a release finds a cloud that an earlier run did not take over, it sets `pivotOwed`, and the engine runs `ownership-pivot` again although it had ended well.
- `custody-proof` no longer asks that the cloud refuses the first key. It asks that the report is empty, that no parent access is left and that no Secret of the parent is left. With an adopted key it does not write `rotation.lastSucceededAt`, because nothing was rotated.
- The body field `cloudCredentialRevoked` stays `true`, because an older parent refuses the call without it and refuses any unknown field. The new child adds the query parameter `credential=adopted`, which an older parent ignores, as it ignores `heldState`. A parent that knows it writes `credentialAdopted: true` on the tombstone, so no record says that a key was revoked which was not. The runbook says that an older parent logs "released" with that untrue field.
- **The parent's comparison.** The parent may use the same key for itself, or know it from another record. It compares at the creation and once more at finalise. The second comparison is saved on the record *before* the first purge, and every later answer, also after a purge that was interrupted, gives the saved result. A comparison that cannot be made counts as `true`. The report gives, for each cloud, `operatorCredentialSame` (the parent's own operator credential is this key) and `credentialKnownElsewhere` (another record or tombstone carries its fingerprint, decision 4).
- **Who writes the result down.** `release-call` writes `shared: true` to the first key's record in the secret store and to the status before it is recorded as done, when either field is true *or absent*. In the same step, before it is recorded as done, it adds the key's fingerprint to the lasting list `sovereign-shared` (decision 4): the record goes away with the key, the finding must not. The list takes more keys than the parent's finding names, by one rule: every key in use at the release goes there unless everything that speaks of it says `false` for this very key. For the first key that is the parent's report, the document and the key's record; for an own key beside a different first one it is its record. An older parent sends neither field, so a key that an older parent has released counts as shared. When `operatorCredentialSame` is true the parent goes on holding the key for itself, the release does not wait for that, and no text may say that the parent no longer knows the key.
- An erased copy is not a forgotten one. Until decision 3 has run, the first key is a key that the parent has known, and the console says so. The fingerprint on the tombstone is not a copy: the key cannot be computed from it.

A wipe after the hand-over does not need the parent's copy: the parent already answers 409 `released`, and the owner's `sovereign-ops decommission` takes the key from the Sovereign's exported variables. An export made before the key was replaced holds a key that is being ended, so the runbook requires a new export after `cloudKey.replacedAt`.

`cutoverComplete` is written when the eleven steps have passed. It says nothing about the replacement of the key.

### 3. After the cutover the Sovereign replaces the key by itself

`sovereign-ops rotate-credential`, which already stores, propagates, verifies and rolls back a key, performs it. A CronJob `catalyst/cloud-key-replacement` in the primary region runs it every ten minutes and ends at once while `cloudKey.state` is `settled` or `notice` and no key waits at `sovereign-next`, or before `cloudKey.nextAttemptAt`. The monthly `credential-rotation` uses the same code. Both take the Lease `catalyst/credential-rotation`.

**Every way in has the same gate.** The new CronJob, the monthly one, a rotation asked for by `CLOUD_CREDENTIAL_ROTATION_NONCE` and a Job started by a route each check, before their first call to the cloud, that `cutoverComplete` is `true`, that `custodyHolder` is `self`, and the mark of decision 4. If one of the first two does not hold, the run changes nothing and ends with exit code 0. There is one exception, for safety, because a lost status must not leave a reader cut off: while the store records that the key being replaced is switched off, a run without the first two conditions may check the readers and set that key `Active` again. It may do nothing else; steps 10 and 11 need the whole gate.

**What the monthly run does:**

| It finds | It does |
|---|---|
| A replacement that is not finished | Nothing; the new CronJob goes on with it |
| `ownKey.api: caller`, the key in use not shared, whether the Sovereign made it or the owner entered it | Starts a new replacement: the same steps, with the key in use in the place of the first key |
| A shared key, on any pack | Nothing, exit code 0; the notice stays as it is |
| `ownKey.api: none` | Nothing, exit code 0, no failed Job and no `rotation.lastError`; the notice stays as it is |

A key that waits at `sovereign-next` is taken in the last two cases as well. In mode `minted` the run rotates as today, behind the same gate; a minted key counts as not shared.

It is a saga with one orchestrator. Its state is in the Sovereign's secret store and in the status ConfigMap, never only in the process. A wait longer than one slot of the CronJob is not slept through: the run writes `cloudKey.nextAttemptAt`, ends, and a later run goes on from the recorded step.

| # | Step | If it fails or the run ends here |
|---|---|---|
| 1 | Check that the key is not shared (decision 4). No call to the cloud comes before this. A key that counts as shared is added to `sovereign-shared` before the step is recorded as done; a mark that could not be read is not a finding and adds nothing | Notice |
| 2 | Inspect: the caller is a user, not the root of the account and not a role session. **With no recorded intent** it holds exactly one key, and that is the key in use. **With a recorded intent** it holds the keys recorded there and no other | Notice with the reason; nothing changed |
| 3 | Record the intent at `sovereign-minted`: request id, time, the id of the first key | Run again: go on from the record |
| 4 | Make the new key, signed with the first key, and add it, with its id and the time of the call, to `sovereign-minted` before any other use | Run again. When the answer is in hand and only the write to the store fails, the same process deletes the key it has just made. A key made by a call whose answer was lost has a secret nobody knows and an id that was not recorded: it is left alone, and the notice `unconfirmed-key` names the end of its id and its time |
| 5 | Probe the new key until the cloud accepts it; a new key takes time to be known everywhere | Compensation: delete the new key. The first key was never touched |
| 6 | Write the first key to `sovereign-previous`, the new one to `sovereign`, then to every reader of every region | Compensation: write the first key back everywhere, read back every reader and every control-plane node on it, and only then delete the new key |
| 7 | Wait until each reader runs on the new key, each day-2 unit has reconciled once with it, and a plan of the base passes with it; write `cloudKey.replacedAt` | The same compensation |
| 8 | Wait until the first key has not been used for `CLOUD_KEY_QUIET_HOURS`, at least 24 hours, counted from the end of step 7 at the earliest, plus the delay with which the cloud reports a use. The last use must be *readable* (below). Where the object storage signs with the cloud key, the count starts only when K3s on every control-plane node was started after its file changed. In the same time wait for the backup: in every region an etcd snapshot and a secret store snapshot younger than `cloudKey.replacedAt` lie in the bucket, whole by size and checksum | The run looks again. A node whose K3s has not been started since gives the notice `reader-held` with its name: "ends by itself at the node's next restart". After seven days with a use in each quiet span the notice is `still-used`, after seven days without a readable answer `use-unreadable`. The new key stays in use and the first one stays valid |
| 9 | Read the mark again, directly before. Read the list of the signing user's keys with the new key: the first key must be in it and must not be the key in `sovereign`. Write the intent to switch off and its time to `sovereign-minted`, then set the first key `Inactive`, signed with the new key, and read that state back from the cloud; `cloudKey.state: disabled`. Every slot then checks the readers and the plan | A first key that is not in the list belongs to another user: nothing is switched off, and the owner is asked to delete it (decision 5). Compensation: set it `Active` again |
| 10 | Not before `CLOUD_KEY_DISABLED_DAYS`, at least 7 days after step 9, with every reader healthy in all that time: read the mark again, and read from the cloud that the first key is in the list and `Inactive`, both directly before, then delete the first key. Probe it until the cloud has refused it three times over five minutes; write `cloudKey.firstKeyEndedAt` | Run again. Without that reading nothing is deleted. A key that is gone counts as done only when this step recorded its own delete call before |
| 11 | Add the first key's fingerprint to the list of replaced keys in `sovereign-shared`. Remove `sovereign-previous`, `sovereign-minted` and `bootstrap` from the secret store with all their versions, and `sovereign-next` only when its fingerprint is that of the key in use; `cloudKey.state: settled` | Run again |

**The rule of the order:** at every moment the key in `sovereign` is one that the cloud accepts, and the first key is ended only after every reader was read back on the new one. Up to step 9 the safe failure is two valid keys. Step 10 is the only one that cannot be undone.

**The rule of the recorded id:** the product switches off or deletes a key only when this Sovereign recorded its id, at step 3 for the first key and at step 4 for the new one. The one exception is in step 4: the process that holds the cloud's answer may delete the key named in it. Any other key of the user is never touched; the notice names it instead. A key that the owner entered is recorded too, but no compensation deletes it.

**The mark at steps 9 and 10.** If the mark says shared, or cannot be read, the first key is not switched off and not deleted; if it is switched off already, it is set `Active` again. Then comes the notice, and the first key is left alone.

**When the last use is readable.** An empty answer, an error, or a time before the last call that the run itself signed with the first key is *not readable*: the count of 24 hours does not start, and step 9 is not reached. That call is the one of step 4; for a key that the owner entered it is one read call signed with the old key at the start of step 6. Its time stands in `sovereign-minted`, and the rounding of the cloud's answer, measured with the delay, is allowed for. "Never used" is therefore never read as quiet: the product knows of one use.

**A probe is a use.** From the end of step 7 until its deletion nothing of the product signs with the first key, the gate included and K3s's own schedule excepted as long as step 8 waits for it; its state is read from the list of keys, signed with the new one.

**The time of step 9** in `sovereign-minted` is written before each call that switches the key off; `cloudKey.firstKeyDisabledAt` only shows it. When it is missing, the seven days start again.

**A key entered during a replacement** waits at `sovereign-next`, and the console says so.

- While the first key is `Active` (before step 9, or set back), it is taken at once: the running replacement goes back by its compensation, and the entered key then starts at step 5. A new key that the Sovereign made is deleted by that compensation; one that the owner entered is left alone and named.
- While the first key is switched off, it waits until step 11 has ended. The same run then goes on with it.
- A replacement that leaves the old key alone, because it is shared or because its end is the owner's act, is finished for this purpose at the end of step 7. The entered key then starts a new replacement, and nothing is written back, because the owner may have deleted the old key by then. The notice goes on naming that old key by the end of its id, as one the Sovereign can no longer check.

**The two times.** 24 hours and 7 days are floors: a smaller value is read as the floor. The cloud's own guide advises to wait several days, to switch off first and not to delete at once (IAM User Guide, "Update access keys"). Waiting costs nothing: from step 9 on, what the parent knew is worth nothing. The delay of the last-used date is stated on no page; package B measures it, and without a measured value step 9 is not reached. While the first key is switched off the console offers "Something still uses the old key: switch it on again".

Every step reads the state first and does nothing that is already done. A transient failure is retried with exponential backoff from ten minutes to six hours, with random jitter of up to half the interval; the times are in `cloudKey.attempts` and `cloudKey.nextAttemptAt`. **While the first key is switched off there is no such pause**: every slot runs until the readers are healthy or the key is `Active` again. A missing right, a full limit or an unsuitable identity is not retried: it is a notice, and "check now" runs it again.

**Removing the old entries (step 11).** An overwritten value stays readable in the store as an older version, so writing over it is not enough. The store's KV version 2 engine removes a path with all its versions by `DELETE secret/metadata/<path>`. Today the policy `sovereign-ops` has create, update and read below `data/catalyst/cloud/` and nothing on the metadata there. This record gives it `delete`, and no other right, on the metadata of exactly four names: `secret/metadata/catalyst/cloud/+/` with `sovereign-previous`, `sovereign-minted`, `sovereign-next` and `bootstrap`. The same form is in force for the hand-over archive. The store client of `sovereign-ops` gets the matching call; a path that is absent counts as removed. It needs the version of `bp-openbao` whose policy carries the four rules and the `sovereign-ops` image with the call. Where the store still refuses, step 11 stays open and is repeated; the key is ended by then, so nothing else waits for it. `sovereign-next` is removed as soon as its key has moved to `sovereign`, and never while it holds another key. The older versions of `sovereign` and of the readers' paths are not removed: they hold an ended key until the store drops them, or, after a shared key, one that is still valid elsewhere.

**Readers.** The list stays with each pack (`workspaces/bring-up-readers.yaml`, the base's secret inputs, the day-2 inputs, the object storage where it signs with the cloud key). Two readers of the `huawei` pack need a person's hand today and must not:

- *The node disk driver* updates only when its Pod is deleted, and a replaced Pod drops the mounts of its node. A new command `sovereign-ops roll-storage-nodes` takes one node at a time: it takes the node-reboot lock that kured uses, under a holder that is no node's name and with a time limit, cordons, evicts through the eviction API so that every PodDisruptionBudget holds, waits until no volume of the driver is attached, lets the existing node roll replace the Pod, waits until it is Ready with the new key, and uncordons. If a node cannot be emptied within its limit it is uncordoned, the first key stays valid and the notice `reader-held` names the node; a database with one instance and a budget that forbids its eviction is such a case. It never forces an eviction and never deletes a Pod with a mounted volume.
  - It never evicts its own Pod: it leaves the node it runs on for last, ends, and the next run is scheduled on another node and does that one.
  - It marks the node with the annotation `catalyst.openova.io/storage-roll` before it cordons. Each run first uncordons a node that carries the mark and no live run, so a crash leaves no node cordoned. A node that was cordoned without the mark is never uncordoned.
- *The etcd snapshots* use a key pair in a file on each control-plane node. **ADR-0036 B3 holds: it stays that file, readable by root only, and never becomes a Secret object. K3s is not restarted.**
  - *Why no restart is needed.* The snapshot that K3s takes on its own schedule uses the key K3s read at its start. The command `k3s etcd-snapshot save` reads the configuration files at every call and sends the key with its request to the running server (K3s source, release 1.35, `pkg/cli/etcdsnapshot` and `pkg/configfilearg`). A changed file is therefore in use at the next call.
  - *Who changes the file.* A Plan `etcd-snapshot-key` of `bp-system-upgrade-controller`, as that chart already runs `node-ssh-trust` and `api-admission-gate`: one privileged Job on one control-plane node after the other, a node that joins later included. It runs `sovereign-ops etcd-snapshot-key`. Its channel answers with a version made of the first 16 characters of the pair's fingerprint, 8 characters of the request id and the direction, `to` or `back`. A changed key starts the Plan and no person does, and a way back is always a new version: the controller passes over a node whose last Job had the same one. The version stays below the 63 characters of a label. The chart renders it only where the object storage signs with the cloud key.
  - *How the key gets there.* `sovereign-ops` writes the key pair to the reader path `kube-system/etcd-snapshot-key` of each region's secret store (`handoverReaders` of `bp-openbao`, which gives the writer's right only). A Plan cannot mount a projected token, so the Job requests a short-lived one for the audience `openbao`, for its own service account and no other (`create` on `serviceaccounts/token` for that name), and logs in with the new store role `etcd-snapshot-key`, which may read that one path; the admission rule that guards the accounts of `kube-system` names this account for the upgrade controller, as it names the two others. No Secret object, no argument and no log holds the pair.
  - *What it does on the node.* (1) It proves that the node's API server and etcd are healthy, and stops if they are not. (2) It sets the node's mark `catalyst.openova.io/etcd-snapshot-key` to `changing`. It writes the file anew with only the two key values changed, reads it back, compares every other setting, and puts it in place by one rename. (3) It takes a snapshot with `k3s etcd-snapshot save` under the scheduled name, so that the retention covers it, and sees it arrive in the bucket. (4) It proves the health again and only then sets the mark to the fingerprint of the pair. If (3) or (4) fails, the same process puts the old file back on the node, leaves the mark at `changing` and fails, so the controller repeats the Job. If the process dies in between, the mark says `changing` and the next Job goes on.
  - *What the mark means.* Once a replacement has begun, a mark that is `changing` or missing says that the key of the node is not known, never that it is the first key. While one node is in that state neither key is ended: step 7 does not pass, and a compensation does not delete the new key before every node's mark was read back on the first one.
  - *Until the next start of K3s* the server's own schedule still uploads with the old key. The command installs one systemd timer on the node, 30 minutes after each scheduled time. It looks in the bucket for the scheduled snapshot of this server. Only when none younger than one hour is there, because K3s's own upload has failed, it runs `save` under the scheduled name and then `prune` with the retention of ADR-0036 B1. So there is one upload for each scheduled time, and interval, retention, history, path and file names stay those of B1.
  - *The first key is in use until K3s starts again.* That upload is a use at the cloud (*inferred*), so step 8 cannot count before it ends. Once K3s was started after the file changed, the timer says so on the node with the annotation `catalyst.openova.io/etcd-snapshot-key-loaded`, which holds the fingerprint of the pair K3s has loaded. Step 8 waits for it on every control-plane node. The uses are not subtracted instead: the cloud's answer does not say who used the key. `ownKey.api: caller` on `huawei` needs this part; on `aws` the storage has a key of its own and nothing waits.
  - *Limits.* The first act of this part is to measure the call on the pinned K3s release and on the oldest one installed. Where it does not work, no file is changed, the first key stays valid and the notice is `reader-held`. That a restart of a single control-plane node is a person's decision stands in the settings of `platform/kured`, in no decision record; this choice leaves it untouched.

### 4. A shared key is never replaced and never ended by the product

The create request says whether the key is used elsewhere: `cloudCredentialShared`. **Absent means shared.** A Sovereign that was created before this record, or by a caller that does not know the field, therefore keeps its key and gets the notice.

- **Who sets it.** The create form and the form for a new key ask: "Is this key used by anything else?" with the answers "Yes", "No" and "I do not know". No answer is preselected, and the form is sent only with one. Only an explicit "No" sends `false`; "Yes" sends `true`, and "I do not know" sends nothing. The tools that create test installations send `true`. *Not built yet:* the question in both forms (package C). Until then neither form sends an answer, so their keys count as shared.
- **The mark speaks of one key.** It is a pair: the value, and a fingerprint of the key it was given for. Both stand together on the deployment record, in the variables document and in the secret store. A mark whose fingerprint is missing or is not that of the key in question says nothing about it, and that key counts as shared. So a mark never passes from one key to another: the document speaks of the key of creation only, an entered key carries its own answer from the form, and a key that the Sovereign made itself is `false`. The lasting list `sovereign-shared` wins over every later answer. Every writer of `sovereign`, a rollback included, writes `origin`, `shared` and `fingerprint` with the key. *Not built yet* for the route for a new key and for `rotate-credential`: they write the key without the three fields, and it counts as shared.
- **The fingerprint** is an HMAC-SHA256 over a fixed label, the pack's name and the key id (empty where the pack's key has none), keyed with the secret part of the same key, written in lower-case hexadecimal. Both are trimmed of white space first. Parent and Sovereign use one function, which picks the fields by their names: a field with `secret` or `token` in its name is the secret part, a project, a region and the object storage's fields are left out, and the rest is the id. The pack's profile says the same (`.keyIdField`, `.keySecretField`), and a test holds both alike for every shipped pack. A name that the function reads wrongly gives another fingerprint, and the key counts as shared. Parent and Sovereign compute the same value with nothing to exchange. Nobody can compute the key or its id from it, and a mark names its key only by the fingerprint, never by the key id.
- **What the parent does with it.** It keeps the fingerprint on each deployment record and on each tombstone.
  - A create whose key belongs to a record or tombstone that is marked `false` is refused with one clear line: this key belongs to a Sovereign that may replace it; use a key of its own. The line names the other Sovereign only to somebody who may read its record. The answer in the request does not matter, because the other Sovereign would end the key.
  - Reuse among records that are shared, or carry no mark, stays allowed, and the parent overrules a `false` of the new request with `true`. It does the same when its own operator credential filled the request or is the same key.
  - Comparison and writing of the record happen under one lock, so two creates at the same time cannot both pass.
  - *What frees a key.* A wipe that ended well, and the owner's decommission of a released Sovereign: `scripts/sovereign-lifecycle.sh`, which runs `sovereign-ops decommission`, then reports it to the parent, and the parent takes the fingerprint off the tombstone. The route is open to the owner of that record and to a sovereign-admin of the parent, who may also call it when the Sovereign was removed in another way; each call is one audit event. A wipe that failed frees nothing. The deletion of a record alone, by a person or by the parent's own clean-up, leaves its id and fingerprint behind, because that Sovereign may still run; a key that cannot be read then is kept as unreadable and counts as shared. One clean-up keeps nothing: that of a failed creation whose cloud was asked and holds nothing any more.
  - *Not built yet:* the parent's route for the report of a decommission and the call of the script. It is a later row. Until then the key of a released Sovereign that is marked `false` stays taken, also after its decommission, and another Sovereign needs another key.
  - A refusal says to use another key. Once the report of a decommission is built, one because of a released Sovereign also names the way to free the key.
  - For a record from before this rule the fingerprint is computed while the parent still holds the key. A tombstone from before has none and cannot be compared.
  - The comparison is made again at finalise (decision 2).
- **How it travels.** Create request, deployment record, the variables document of contract C5 as `CLOUD_CREDENTIAL_SHARED` with `CLOUD_CREDENTIAL_FINGERPRINT`, then `shared` and `fingerprint` beside the key in the Sovereign's secret store, written by `ownership-pivot`, and the status key `cloudKey.shared`. The document has room for one key, that of the primary region's cloud. The mark of a second cloud's key stays at the parent, on the deployment record and its tombstone. The hand-over of the second cloud's state and key to the Sovereign (a later row) does not change that: the Sovereign then holds that key without a mark, so it counts as shared and nothing ends it. What the parent finds at finalise, and every key that counts as shared at the first run of the replacement, goes to `sovereign-shared` (`release-call` and step 1).
- **Where it is checked.** Before the first call to the cloud (step 1), directly before the first key is switched off (step 9) and directly before it is deleted (step 10). Each check reads anew the places that speak of this key by its fingerprint: the document, its record in the store, and the list `sovereign-shared`. If one says shared, if one cannot be read, or if none says `false`, the key is shared. *Not built yet:* the three checks belong to steps that package B brings; nothing switches off or deletes a key before them.
- **Changing it.** `true` can be set at any time, by the route of decision 6, which adds the key's fingerprint to `sovereign-shared`; nothing ever removes one. No route turns the mark of a key to `false`; only a new key with its own answer can be `false`. *Not built yet:* that route.
- **An old key does not come back.** The route for a new key refuses a key whose fingerprint is that of the key in use, of the key being replaced, or of a key in the list of replaced ones. The run refuses in the same way, before its first use, an entered key whose key id is that of one of the first two. *Not built yet* but for one part: today the route refuses the key the Sovereign was created with, and no other.

After the owner has entered a new key on a Sovereign whose first key is shared, the Sovereign moves to the new one and leaves the first alone. It neither ends it nor asks for its end; the notice says that others may still use it.

### 5. Where the Sovereign cannot do it, a notice asks at a convenient time

Nothing is held up. The console shows a notice on the cutover card, in the notification list and under Settings, Cloud credentials. It can be put aside for seven days and comes back until the case is settled. It contains:

1. what is asked and why, in one sentence for each reason;
2. a link to the access key page of the cloud, through single sign-on where an address for it is set, otherwise the plain page;
3. the numbered steps of the pack;
4. the form for the new key, which exists today, with the question of decision 4;
5. only after every reader runs on the new key, and never for a shared key: "You can delete the old key now", with the last four characters of its id and the button "Check now".

A key entered here is written to `sovereign-next` and takes the way of decision 3 from step 5 on. The mark of the old key does not hold this move back; it decides only what is said about the old key afterwards. In place of steps 9 and 10 the notice asks the owner to delete the old key, and the Sovereign proves that the cloud refuses it. On a pack with `ownKey.api: caller` and an old key that is not shared, the Sovereign does steps 8 to 10 itself, if the entered key belongs to the same user as the old one; if it does not, step 9 finds that out and the owner is asked. What happens to a key that is entered while a replacement runs is said in decision 3. A key at `sovereign-next` that the cloud refuses gives the notice `new-key-refused` and is removed.

Single sign-on is a property of the pack. The profile field exists and all three packs start with `none`. For `aws` it needs a trust in the owner's account, and there the notice is the exception. For `huawei` nobody has yet read whether its console accepts an identity provider.

### 6. Names

| Kind | Name | Meaning |
|---|---|---|
| Create request, deployment record; body of the route for a new key | `cloudCredentialShared` (true, false, absent) | Absent reads as true |
| Deployment record, tombstone | `cloudCredentialFingerprint` | The key the mark speaks of (decision 4) |
| C5 key | `CLOUD_CREDENTIAL_SHARED` (`true`, `false`; default `true`) | The mark in the variables document |
| C5 key | `CLOUD_CREDENTIAL_FINGERPRINT` (default empty: the mark reads as shared) | The key that mark speaks of |
| C5 key | `CLOUD_KEY_QUIET_HOURS` (default and floor 24), `CLOUD_KEY_DISABLED_DAYS` (default and floor 7) | The two times of decision 3 |
| C5 key | `CLOUD_ACCESS_KEYS_URL` (https address; default empty: the profile's) | The access key page of a cloud whose console address belongs to the installation |
| C5 key | `CLOUD_CONSOLE_SIGN_IN_URL` (https address; default empty) | The address that opens that page through single sign-on |
| C5 key | `CLOUD_CREDENTIAL_MODE` | Values unchanged; `supplied` has the meaning of decision 1 |
| Kit key | `CLOUD_AUTH_URL` | Exists. The identity address of the `huawei` pack, for its adapter |
| Profile | `spec.identity.ownKey.api` (`caller`, `none`), `.keysPerIdentity`, `.keyIdField`, `.keySecretField` | The two fields are set for every pack (`.keyIdField` empty where the key has no id). Whether the calling identity can make a key of its own. `aws`: `caller`; the others: `none`. `caller` requires every verb of the adapter below, the time of last use included |
| Profile | `spec.identity.console.accessKeysURL`, `.signIn` (`none`, `saml`, `oidc`), `.steps` | What the notice shows |
| Adapter | interface `OwnKeyManager`; verbs `own-key-inspect`, `own-key-make`, `own-key-disable`, `own-key-enable`, `own-key-delete` of `provider-identity` | Present exactly when `ownKey.api` is `caller`. It does not mint identities, so `identity.mode` stays `supplied`. `own-key-inspect` gives the user, the list of its keys with the state of each, and the time of last use |
| Secret store, `.../sovereign` | `origin` (`creation`, `replaced`, `owner`), `shared`, `fingerprint` | Beside `credentials`, `keyId`, `mode`, `storedAt`. The same three fields at `bootstrap`, `sovereign-previous`, `sovereign-minted` and `sovereign-next` |
| Secret store, `.../sovereign-minted` | `requestId`, `intentAt`, `firstKeyId`, `firstKeyUsedAt`, `disableIntentAt` | The state from which a run resumes: the intent of step 3, the time of the last call signed with the first key, and the time of step 9 |
| Secret store, `.../sovereign-set-aside` | the fields of `.../sovereign` | The own key that the cloud refused at the pivot (decision 1). No step takes it |
| Secret store, `.../sovereign-shared` | `fingerprints`, `replaced` | The keys that count as shared, written by `release-call`, by step 1 and by the route; the keys that were replaced, written by step 11. It holds no key, is only added to, by check-and-set, and no step removes it |
| Secret store, reader path | `kube-system/etcd-snapshot-key`; role `etcd-snapshot-key` | The key pair of the etcd snapshots, for the Plan of the same name |
| Status ConfigMap | `ownerKeyRequest` | JSON object `provider`, `fields`: the cloud refuses every key the Sovereign has (decision 1). It never holds a value |
| Status ConfigMap | `pivotOwed` (`true`) | A step after `ownership-pivot` found a cloud that is not taken over; the engine runs that step again (decision 2). It goes when a run ends well |
| Status ConfigMap | `pivot.planKey` | The fingerprint of the key the last plan passed with |
| Status ConfigMap | `cloudKey.state` (`first`, `replacing`, `disabled`, `settled`, `notice`), `cloudKey.step`, `cloudKey.shared`, `cloudKey.notice`, `cloudKey.attempts`, `cloudKey.nextAttemptAt`, `cloudKey.replacedAt`, `cloudKey.firstKeyDisabledAt`, `cloudKey.firstKeyEndedAt`, `cloudKey.fingerprints` | `disabled`: the first key is switched off and not yet deleted. `replacedAt`: every reader runs on the new key. `cloudKey.notice` is a JSON object: `reason`, `provider`, `fields`, `keyIdEnd`, `since`, `checkedAt`, `detail`; it can stand beside any state. `cloudKey.fingerprints` is a JSON object: `current`, `old` |
| Notice reasons | `shared-key`, `no-api`, `unsuitable-identity`, `right-missing`, `limit-reached`, `unconfirmed-key`, `new-key-refused`, `reader-held`, `still-used`, `use-unreadable`, `end-refused`, `first-key-still-valid` | |
| Routes (C9) | `PUT /api/v1/sovereign/cloud-key`, `POST /api/v1/sovereign/cloud-key/check`, `POST /api/v1/sovereign/cloud-key/shared` | Owner only. The first writes the key at `sovereign-next`, the third the fingerprint of the key named in its body (`current` or `old`) at `sovereign-shared`; each starts one Job from the CronJob. Reading is `GET /api/v1/sovereign/cloud-key` |
| Route of the parent (C9) | `POST /api/v1/deployments/{id}/decommissioned` | The owner of the record or a sovereign-admin of the parent. It takes the fingerprint off the tombstone of a released Sovereign and writes `credentialFreedAt`. Not built yet, a later row |
| Job, command | CronJob `catalyst/cloud-key-replacement`; `sovereign-ops rotate-credential --first`; `sovereign-ops roll-storage-nodes`; `sovereign-ops etcd-snapshot-key` | |
| Plan, channel | Plan `kube-system/etcd-snapshot-key`; ConfigMap `catalyst-infra/etcd-snapshot-key` (key `version`), served at `/channels/etcd-snapshot-key` by the inventory controller that serves `machine-access` | |
| Node | timer `etcd-snapshot-key.timer`; annotations `catalyst.openova.io/storage-roll`, `catalyst.openova.io/etcd-snapshot-key-loaded` | `catalyst.openova.io/etcd-snapshot-key` exists; it holds the fingerprint of the pair, and new is the value `changing`. Missing no longer means the pair of the first boot once a replacement has begun |
| Finalise | query parameter `heldState` (`r<n>[/tofu-state/<unit>]:<serial>:<lineage>`, one for each state of a further cloud), answers 409 `state-not-held` and 400 `bad-held-state`; query parameter `credential=adopted`; tombstone `credentialAdopted`; report `operatorCredentialSame`, `credentialKnownElsewhere` | The two report fields are JSON objects: the pack's name of each cloud of the Sovereign, and true or false |
| Events (C3) | No new subject. Audit types `cloud-key-entered`, `cloud-key-check-requested`, `cloud-key-marked-shared`, `cloud-key-freed` on `catalyst.audit.recorded.v1` | |

`sovereign-ops` performs the replacement and reads back: the probe of each key, the fingerprint and the roll of every reader, the plan of the base, the time of last use, and the refusal of the first key.

### 7. What becomes of today's pieces

- `PUT /api/v1/sovereign/cutover/own-cloud-key` stays for one release as a second address of the new route. Until package C it is open exactly while `ownerKeyRequest` stands, and answers `not-requested` otherwise; with package C it is open after the cutover as well. It goes on refusing the key the Sovereign was created with, by the rule of decision 4. A key that comes without the answer of decision 4 counts as shared.
- The form is reused in the notice. The card's text "Waiting for you" goes.
- `ownerWait` and `ownerWaitStep` with their four reasons are no longer written. The engine still reads them for one release, so that a cutover that waits at the upgrade goes on at the next run. `ownerKeyRequest` stays with one meaning: the cloud refuses every key the Sovereign has (decision 1). It is no wait, the step has failed, and a run that finds a working key removes it.
- The runbook section on the two acts becomes the section on the notice. The hand procedures for the disk driver and the snapshots stay as a way out when a command names a node. The restore procedures of etcd and of the secret store say that a copy older than `cloudKey.replacedAt` brings back an ended key.

### 8. The gate

| Check | It fails when |
|---|---|
| SOV-G02, extended | the status of the run ever shows `ownerWait`; a unit test beside it fails when a cutover step can return a wait for the owner |
| SOV-G05, changed | a place of the parent is not empty, in any working directory of the id. It no longer relies on the first key being refused |
| SOV-G13, changed | a rotation asked for by the check ends in a failed Job; on a pack with `ownKey.api: caller` and a key that is not shared, the last replacement has not brought every reader to its new key; on any other, `cloudKey.notice` is missing |
| SOV-G20, new: the Sovereign replaces its own cloud key | `cloudKey.replacedAt` is missing or a reader is on the old key. After that it judges by the time: before the two waits are over, the first key was switched off or deleted too early; after them, it is still in the list of the user's keys. The check reads that list signed with the new key and never signs with the first one, because each such call would start the quiet time again. The end is therefore judged on the standing environment, not in the run that installs it. The check makes a user of its own with one key, the rights to provision a Sovereign and the six rights above, creates the Sovereign with `cloudCredentialShared: false`, and removes the user with the Sovereign |
| SOV-G21, new: a shared key is kept | on a Sovereign marked shared, or without a mark, the number or the state of the keys changed, read from the list of keys, two hours after the cutover and at every later run |

The failure points of the saga are proven by unit tests that stop the run after each step and start it again against a stand-in of the cloud, with a clock of their own for the two waits. The verbs of the adapter are proven in one run against the cloud, with a user made for that test: make, use, read the last use, switch off, switch on, delete.

## Alternatives rejected

- **Keep the two acts and explain them better.** The chain would still end only when a person comes.
- **Replace the key during the cutover.** A slow roll or a missing right would hold the cutover, which is the fault this record removes.
- **Trust that a key is not shared when nothing says so**, or when a box was left unticked. The error would stop other installations and cannot be undone. The opposite error costs one notice.
- **Ask the cloud whether the key is shared.** The time of last use shows a use, never its absence. It is a second guard, not the mark.
- **Delete the first key without the inactive state, or after an hour of quiet.** A job that runs once a night would lose its key for good, and nothing is gained: a switched-off key is worth nothing to anybody.
- **Delete an unknown new key because it is fresh and unused.** The cloud gives no request id, so the product cannot prove that it made the key; it may be another installation's.
- **A fingerprint keyed with a secret of the parent.** The Sovereign could not check which key the document's mark speaks of without being given that secret.
- **The etcd key in a K3s configuration Secret.** K3s would read it at every snapshot, but ADR-0036 turned it down: the key would sit in every snapshot that it protects.
- **Restart K3s to load the changed file.** In a region with one control-plane node that is an outage of its API server, and a bad file would leave the region without the API that should repair it.
- **Let the parent replace the key.** It would know the new key as well.
- **Mint an identity on `aws`.** It needs the right to create users and to give them rights, far more than a key of its own.

**Patterns.** Saga with orchestration and compensations, resumed from its recorded state; the pivot transaction is step 10. Level-triggered reconciliation; idempotent retries with exponential backoff and jitter; one writer by Lease. Consistency before availability for the end of the key: when a state cannot be read, nothing is ended. Least privilege: the rights are those on the caller's own keys, and one path for each reader. The trust boundary is the console's route: its input is checked there and nowhere inside. Graceful degradation to a notice. Anti-corruption layer: the pack's adapter.

**Threats of the new surface (STRIDE).**

| Threat | Answer |
|---|---|
| Spoofing: somebody else enters a key | Owner role only, five calls a minute, and the key must pass a probe and a plan of this Sovereign's base, so a key of another account changes nothing |
| Tampering: the mark is changed to `false` | No route does it; every place that speaks of the key is read, and any one saying shared wins; a mark for another key says nothing |
| Repudiation | One audit event for each call; each step of the saga is in the status |
| Information disclosure | The routes cannot read a key. No answer, log, event or status holds a value; of a key id only the last four characters are shown, and a fingerprint tells only that two keys are equal. The refusal of a create tells its caller, who holds the key, that it is in use. The addresses in the notice must be https and come from the pack or the variables document, never from a request |
| Denial of service: the key is ended while in use | The order of decision 3, the quiet day, the seven days switched off and the way back |
| Elevation of privilege: the right to make keys | It is limited to the caller itself. Whoever holds the key could already act as that user |
| Elevation of privilege: a privileged Job on the control-plane nodes | The upgrade controller runs such Jobs already and alone creates them; `sovereign-ops` gets no right to. The Job's account reads one path of the store and marks nodes. The Job itself is root on a control-plane node and could read everything there, as the Jobs of the two existing Plans can; its image is our signed one, named by its pin. Whoever writes the channel's ConfigMap can only start the same change again |

## Consequences

- A Sovereign becomes independent without a person, on every pack.
- On `aws` with a key of its own, the parent's knowledge of the key is worth nothing about a day after the cutover, when the key is switched off, and the key is gone about eight days after it. On the other packs and for a shared key it stays valid until the owner acts. The console says this, and "independent" does not claim more.
- On `aws` the parent also knew the separate key of the object storage, because it lies in the state that the parent held. That bucket holds the state, the database copies and the snapshots. This record does not replace that key. Its replacement is a task of its own: a new key of the storage identity made by the base Workspace, brought to its readers, and the old one ended in the order of decision 3. Until it is done the console names that key too as one the parent has known.
- The first key must carry the right to manage its own keys, or the Sovereign shows a notice. The list of rights in the pack's README grows by six actions.
- Existing Sovereigns get the notice after their upgrade and no automatic replacement, because they carry no mark.
- A key cannot be used for a second Sovereign while the first one's record says that it is not shared, also after the first one was released, until its decommission was reported. The report is not built yet, so until then such a key stays taken.
- Where the object storage signs with the cloud key, the first key is switched off only after each control-plane node's K3s was started once more for another reason. Until then the parent's knowledge of the key keeps its worth, and the notice says which node is waited for.
- On `huawei` the nodes are emptied one after the other when a new key is entered. Applications with a single replica restart once.
- On a Sovereign on two clouds the replacement covers the key of the primary region's cloud. For the key at the second cloud the notice is shown until the readers there are listed and proven.
- An identity whose key was used elsewhere although somebody answered "No" is protected by the comparison of the parent, the time of last use and the seven days switched off. The parent cannot see a use by a tool, by an installation of another parent, or by a Sovereign whose tombstone is older than the fingerprint. A use less often than once a day is not seen before the key is switched off; it fails from then on and can be brought back for seven days. A use less often than once a week fails for good.

## Shipped via

Three packages, A, B and C, that can be built at the same time; each merges alone without changing what the others rely on:

- **A: decisions 1 and 2**, with the mark's way from the request to the status, the fingerprint, its comparison and its release at the parent, the finding of `release-call` in `sovereign-shared`, SOV-G02 and SOV-G05. Its release after a decommission is a later row. It also changes the one sentence of the cutover card: the key is the one the parent has known.
- **B: decisions 3 and 4**, in four parts. B1, B2 and B3 can be built at the same time.
  - *B0, the measurements*, no code: at each cloud, at the identity address of the `huawei` pack among them, make a key, use it, read its last use, switch it off and on, and end it, with a key that is not shared. It gives the delay and the rounding of the last use, and decides whether `huawei` becomes `caller`.
  - *B1, the saga*, with the adapter of `aws`, the policy of the secret store and SOV-G13, SOV-G20 and SOV-G21. It may merge before B0 has ended, because without a measured delay step 9 is not reached. Without A's mark it reads "shared" and does nothing. Until C is merged its notice stands in the status only.
  - *B2, the key of the etcd snapshots*: the Plan, its command, timer, channel, store role and admission rule. Until it is merged such a node is `reader-held`.
  - *B3, `roll-storage-nodes`* with its rights. Until it is merged such a node is `reader-held` too.
- **C: decision 5**, with the routes, the notice and the question in both forms. Without B it shows nothing. Until it is merged the create form sends no mark, which reads as shared.

## Amended 2026-12-30

This section records where the first build of package B and of `roll-storage-nodes` differs from the text above, or settles what the text left open. The text above stays as it was decided.

**The saga (decision 3, package B1).**

1. SOV-G20 and SOV-G21 are written in the acceptance suite but do not stand in the gate's list yet; only a plan change can add them. The suite reads the list of the user's keys from a file named by `ACCEPT_CLOUD_KEY_LIST`.
2. The delay and the rounding of the last use are one value of the adapter, `lastUseAccuracy`. It is empty until it is measured, and while it is empty step 9 is not reached.
3. The record names no field of the create request for the two times and the two addresses. They have defaults and are changed in the variables document.
4. "Each day-2 unit has reconciled once" has no reading that proves it. It is judged by the units being Synced and Ready after a fixed hour.
5. The `local` pack is a fourth profile. It has `ownKey.api: none`.
6. "Check now" starts a Job named `cloud-key-replacement-manual-*` from the CronJob.
7. The address of the access key page of `huawei` is not known. Its notice has a link only where `CLOUD_ACCESS_KEYS_URL` is set.
8. No reason stands for a missing backup. Step 8 waits for it without a notice.
9. The way back deletes the new key that the Sovereign made unless that key was marked as shared meanwhile; then it is left with the notice `shared-key`. The mark of a key is read directly before every call that deletes it, on every path.
10. A first key that is found marked while it is switched off, or directly after the call that switched it off, is switched on again in the same run.
11. While the last use of the first key cannot be read (point 2), the word of the owner stands in for it: `POST /api/v1/sovereign/cloud-key/unused` with `{"key":"old"}` adds the fingerprint to the list `unused` of `sovereign-shared`, with the audit type `cloud-key-marked-unused`. It is open only under the notice `use-unreadable` and only for a key that is not marked. A use that is reported still counts, every other check of steps 8 to 10 and the seven days stand, and a mark as shared wins over it at any time. The owner is not sent to the cloud for this reason.
12. An entered key is judged and probed before a running replacement is touched for it. One that is refused is taken out of the store with the notice `new-key-refused`, and the replacement goes on.
13. The way back probes the first key before it moves a reader and again directly before the new key goes. Where the cloud refuses the first key and accepts the new one, the replacement turns round and every reader is moved to the new key. Where it refuses both, nothing is removed and a new reason, `no-key-accepted`, asks for another key.
14. The record of the replacement is written by check-and-set, so a run that outlived its Lease stops at its next write.
15. "You can delete the old key" is judged when the page is read, by the mark of the old key itself. A mark that cannot be read counts as one.
16. A key that is left to its owner is named with the answer that was given for it: a key entered as one that something else uses is named `shared-key`, also when the replacement was taken back before any reader moved. A notice carries the fingerprint of its key. The end of a key is offered only where that key is the old key of the status; a notice of a key left earlier offers nothing.
17. That something else uses a key is a fact about its fingerprint, and it only ever goes one way. The fingerprint goes on the lasting list `sovereign-shared` when the key is entered with that answer or with none, before the key itself is written, and again before a run judges it; so the answer outlives a key that the cloud refuses or that another one overtakes. When the same key is entered later as one that nothing else uses, it stays on the list and the owner is told in one sentence. A key that is not taken because it is in use or being replaced is listed when its owner says that something else uses it. A mark is judged anew for the fingerprint it is written beside. The word of point 11 names the old key by its whole fingerprint (`{"key":"old","fingerprint":"..."}`), which the notice carries only while it asks; it is refused with `not-the-old-key` when the old key is another one.
18. An entered key that is the key the Sovereign was created with is not taken either. "Something else uses it" is listed for every key before any check that can refuse it.
19. The record `sovereign-shared` has a third field, `left`: the notes of the keys that were left to their owner, by reason, end of the id, time and fingerprint. They are written there before `sovereign-minted` is removed with its versions, so a run that ends right after the removal loses none. Unlike the lists this field is written anew each time.

**The key of the etcd snapshots (package B2).**

1. One Job repeats for at most six hours. After that the Plan stands until there is a new version, a new image or a changed Plan.
2. The proof of the new pair is a listing of the bucket before the rename and one upload, seen by its own name, after it.
3. The new file is written and compared before the mark becomes `changing`; only the rename comes after.
4. When the process dies between the rename and the proof, the old bytes are gone from the node. The next Job goes forward with the published pair. The way back needs a version with the direction `back`.
5. The Job is root on the node. "May read that one path" is true of its right in the secret store, not of the node.
6. The annotation `catalyst.openova.io/etcd-snapshot-key-loaded` can come up to twelve hours late. It is taken away before each change of the file, the way back included. Where it is missing nothing is known, and step 8 waits.

The fingerprint in both annotations is a SHA-256 over the pair, not the HMAC of decision 4. The Job reads the pair from the secret store over TLS at every stage of the installation, and refuses an address that is not `https`.

## Amended 2027-01-01

Decision 3 says that the chart renders the Plan `etcd-snapshot-key` only where the object storage signs with the cloud key. It is now rendered on every pack that gives first boot a key pair of the object storage and whose kit installs `bp-system-upgrade-controller`: `aws`, whose storage has a key of its own, beside `huawei` and `hetzner`. The text above stays as it was decided.

1. On `aws` a replacement of the cloud key still passes the snapshots by: it publishes no pair for them and waits for no node. The Plan starts no Job until a version of the storage key is published, and nothing publishes one yet. That belongs to the replacement of the storage key, which Consequences names as a task of its own.
2. That replacement ends the old storage key only when every control-plane node of every region carries the fingerprint of the new pair in both annotations: in `catalyst.openova.io/etcd-snapshot-key`, set after an upload with the pair was seen in the bucket, and in `catalyst.openova.io/etcd-snapshot-key-loaded`, set once K3s was started with it. A node that is down, or whose mark is `changing` or missing, keeps the old key valid.
