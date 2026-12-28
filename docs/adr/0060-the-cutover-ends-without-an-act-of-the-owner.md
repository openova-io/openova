# ADR-0060 — The cutover ends without an act of the owner, and the Sovereign replaces its cloud key by itself afterwards

Status: Proposed
Date: 2026-12-28
Supersedes: ADR-0017 in part: in decision 9, for a pack that cannot mint an identity, that the owner supplies a second cloud key before the hand-over can end. The one identity per Sovereign, its place in the Sovereign's secret store and its rotation stay in force.

Nothing of this record is built yet. Statements about the clouds name the page they were read on; a statement marked *inferred* was not read or measured.

## Context

- No shipped provider pack can mint a cloud identity, so every Sovereign runs in `CLOUD_CREDENTIAL_MODE` `supplied`. In that mode the cutover stops twice for a person: `ownership-pivot` waits until the owner enters a second cloud key, and `parent-release` waits until the owner deletes the first one in the cloud's console.
- The owner already gave a key when the Sovereign was created. Asking again in the middle of an automatic chain breaks the zero-touch hand-over, and the Sovereign stays attached to its parent until somebody answers.
- The reason for the two acts is real: the parent has known the first key. That is a reason to replace the key, not to hold the cutover.
- Some Sovereigns are created with a key that other installations use too. Ending such a key stops all of them.

What the clouds allow, for the identity that owns the key:

| Pack | Make and end a key of its own | Limit | Right needed | Proof | Console opened signed in |
|---|---|---|---|---|---|
| `aws` | Yes: `CreateAccessKey`, `UpdateAccessKey` (`Inactive` can be undone), `DeleteAccessKey`; without `UserName` they act on the signing user (IAM API Reference, the page of each action) | Two per user; an inactive key counts (IAM User Guide, "Manage access keys for IAM users" and "How IAM users can manage their own access keys") | `iam:CreateAccessKey`, `iam:UpdateAccessKey`, `iam:DeleteAccessKey`, `iam:ListAccessKeys`, `iam:GetAccessKeyLastUsed` and `iam:GetUser` on the user itself (IAM User Guide, "Permissions required to manage access keys") | `GetCallerIdentity` needs no permission (STS API Reference). That it refuses an inactive or deleted key with `InvalidClientTokenId` is *inferred* | Yes, by SAML or a custom broker, once the account trusts the identity provider (IAM User Guide, "Enable custom identity broker access to the AWS console") |
| `huawei` | Not settled on the cloud this pack was measured on. A spike found no identity route at its API gateway (`docs/ledger/plan/spikes/SOV-070.md`); a later read found that its public identity address answers the reads of the caller's own user and of its access keys. Whether that address also answers the making and the ending of a key is measured by the task that builds decision 3, with a key that is not shared, and the pack says `none` until that measurement says otherwise. The vendor's public cloud has `POST` and `DELETE /v3.0/OS-CREDENTIAL/credentials` (IAM API Reference, "Creating a Permanent Access Key") | Two (My Credentials User Guide, "Access Keys"; public cloud) | None for a user's own key (public cloud) | One read call signed with the key: accepted, or 401 `APIGW.0301` | On the public cloud by SAML or OIDC; a federated virtual user cannot hold a permanent key. Not known for the measured cloud |
| `hetzner` | No API found; a token is generated in the console of the project (Hetzner Docs, "Generating an API token"). That none exists is *inferred*: the API reference could not be read | Not stated | Not applicable | One read call: 200 or 401 | None found (*inferred*) |

So the Sovereign can replace its key by itself on `aws`. On `huawei` the measurement named above decides it. On `hetzner` it needs a person.

## Decision

### 1. No step of the cutover waits for the owner

`ownership-pivot` takes the key the Sovereign was created with as the Sovereign's own key. When `secret/catalyst/cloud/<provider>/sovereign` holds no value, the step writes the first key there with `origin: creation`, probes it, and goes on to the state push and the plan gate as before. A whole key that is already there is kept. A refused key is a failed step with the cloud's answer, not a wait.

An own key that equals the first key is now a valid state. In that state `credential-revoke` moves no driver and revokes nothing: it proves that the cloud accepts the key and that every bring-up Secret holds it.

`CLOUD_CREDENTIAL_MODE` keeps its two values. `supplied` now means: the key given at creation, taken over by the Sovereign. A third value would be refused by every reader of an older image, and Sovereigns that already carry `supplied` must stop waiting too. `minted` is unchanged.

### 2. The parent erases every copy, and proves it

`parent-release` calls the finalise route as before. The parent purges the working directory with its state and variables files, the kubeconfigs, the peer tokens, the other files (the first-boot log among them), the cached clients and snapshots, the job records, the credentials in memory and on the record, and the release token. It then scans every place again, and the custody report must show each one empty.

- `custody-proof` no longer asks that the cloud refuses the first key. It asks that the report is empty, that no parent access is left and that no Secret of the parent is left.
- The body field `cloudCredentialRevoked` stays `true`, because an older parent refuses the call without it and refuses any unknown field. The new child adds the query parameter `credential=adopted`, which an older parent ignores. A parent that knows it writes `credentialAdopted: true` on the tombstone, so no record says that a key was revoked which was not.
- When the parent's own operator credential is the same key, the parent goes on holding it for itself. Before the purge it compares the two and reports `operatorCredentialSame: true`. The release does not wait for that, the key counts as shared (decision 4), and no text may say that the parent no longer knows the key.
- An erased copy is not a forgotten one. Until decision 3 has run, the first key is a key that the parent has known, and the console says so.

A wipe after the hand-over does not need the parent's copy: the parent already answers 409 `released`, and the owner's `sovereign-ops decommission` takes the key from the Sovereign's exported variables. An export made before the key was replaced holds a dead key, so the runbook requires a new export after `cloudKey.replacedAt`.

`cutoverComplete` is written when the eleven steps have passed. It says nothing about the replacement of the key.

### 3. After the cutover the Sovereign replaces the key by itself

`sovereign-ops rotate-credential`, which already stores, propagates, verifies and rolls back a key, performs it. A CronJob `catalyst/cloud-key-replacement` in the primary region runs it every ten minutes and ends at once while `cutoverComplete` is not `true`, while `cloudKey.state` is `settled` or `notice`, or before `cloudKey.nextAttemptAt`. The monthly `credential-rotation` uses the same code. Both take the Lease `catalyst/credential-rotation`.

It is a saga with one orchestrator. Its state is in the Sovereign's secret store and in the status ConfigMap, never only in the process.

| # | Step | If it fails or the run ends here |
|---|---|---|
| 1 | Check that the key is not shared (decision 4). No call to the cloud comes before this | Notice |
| 2 | Inspect: the caller is a user, not the root of the account and not a role session; it holds exactly one key, and that is the key in use | Notice with the reason; nothing changed |
| 3 | Record the intent: request id, time, the key ids seen | Run again |
| 4 | Make the new key and store it at `sovereign-minted` before any other use | Run again. A key made by a call whose answer was lost has a secret nobody knows. It is deleted only when it was created within one minute of the recorded intent and was never used; otherwise it is left alone and the notice names its id |
| 5 | Probe the new key until the cloud accepts it; a new key takes time to be known everywhere | Compensation: delete the new key. The first key was never touched |
| 6 | Write the first key to `sovereign-previous`, the new one to `sovereign`, then to every reader of every region | Compensation: write the first key back everywhere, then delete the new key |
| 7 | Wait until each reader runs on the new key, and a plan of the base passes with it | The same compensation |
| 8 | Check again that the key is not shared. Read when the first key was last used: it must have been quiet for one hour since step 7 ended | Notice `still-used`; the new key stays in use and the first one stays valid |
| 9 | Set the first key `Inactive`, signed with the new key. Watch the readers and the plan for 30 minutes | Compensation: set it `Active` again |
| 10 | Delete the first key. Probe it until the cloud has refused it three times over five minutes | Run again; deleting a key that is gone counts as done |
| 11 | Delete `sovereign-previous`, `sovereign-minted` and `bootstrap`; write `cloudKey.replacedAt` and `cloudKey.firstKeyEndedAt` | Run again |

**The rule of the order:** at every moment the key in `sovereign` is one that the cloud accepts, and the first key is ended only after every reader was read back on the new one. Up to step 9 the safe failure is two valid keys. Step 10 is the only one that cannot be undone.

Every step reads the state first and does nothing that is already done. A transient failure is retried with exponential backoff from ten minutes to six hours, with random jitter of up to half the interval; the times are in `cloudKey.attempts` and `cloudKey.nextAttemptAt`. A missing right, a full limit or an unsuitable identity is not retried: it is a notice, and "check now" runs it again.

**Readers.** The list stays with each pack (`workspaces/bring-up-readers.yaml`, the base's secret inputs, the day-2 inputs, the object storage where it signs with the cloud key). Two readers need a person's hand today and must not:

- *The node disk driver of the first cloud* updates only when its Pod is deleted, and a replaced Pod drops the mounts of its node. A new command `sovereign-ops roll-storage-nodes` takes one node at a time: it takes the node-reboot lock that kured uses, cordons, evicts through the eviction API so that every PodDisruptionBudget holds, waits until no volume of the driver is attached, lets the existing node roll replace the Pod, waits until it is Ready with the new key, and uncordons. If a node cannot be emptied within its limit it is uncordoned, the first key stays valid and the notice names the node. It never forces an eviction and never deletes a Pod with a mounted volume.
- *The etcd snapshots* use a key pair in a file on each control-plane node. K3s can read it from a Secret at every snapshot instead, without a restart, when no other S3 setting is given (K3s documentation, "etcd-snapshot", S3 Configuration Secret). New Sovereigns are born with the Secret. On an installed one the same command replaces the file by the reference to the Secret and restarts K3s, one control-plane node at a time and only while every etcd member is healthy, then proves one upload.

### 4. A shared key is never replaced and never ended by the product

The create request says whether the key is used elsewhere: `cloudCredentialShared`. **Absent means shared.** A Sovereign that was created before this record, or by a caller that does not know the field, therefore keeps its key and gets the notice.

- *Who sets it.* The console's create form sends `false`, unless the person ticks "This key is also used by something else". The tools that create test installations send `true`. The parent overrules a `false` with `true` when its own operator credential filled the request or is the same key, and when another record it holds names the same key.
- *How it travels.* Create request, deployment record, the variables document of contract C5 as `CLOUD_CREDENTIAL_SHARED`, then the field `shared` beside the key in the Sovereign's secret store, written by `ownership-pivot`, and the status key `cloudKey.shared`.
- *Where it is checked.* Before the first call to the cloud (step 1) and again directly before the first key is switched off (step 8). Each check reads the document and the store anew. If either says shared, cannot be read or holds anything but `false`, the key is shared.
- *Changing it.* `true` can be set at any time. Only entering a new key changes it to `false`, and then for the new key alone. No route turns it to `false` for the key in use.

After the owner has entered a new key on such a Sovereign, the Sovereign moves to it and leaves the first key alone. It neither ends it nor asks for its end; the notice says that others may still use it.

### 5. Where the Sovereign cannot do it, a notice asks at a convenient time

Nothing is held up. The console shows a notice on the cutover card, in the notification list and under Settings, Cloud credentials. It can be put aside for seven days and comes back until the case is settled. It contains:

1. what is asked and why, in one sentence for each reason;
2. a link to the access key page of the cloud, through single sign-on where an address for it is set, otherwise the plain page;
3. the numbered steps of the pack;
4. the form for the new key, which exists today;
5. only after every reader runs on the new key, and never for a shared key: "You can delete the old key now", with the last four characters of its id and the button "Check now".

A key entered here takes the way of decision 3 from step 5 on. In place of steps 9 and 10 the notice asks the owner to delete the old key, and the Sovereign proves that the cloud refuses it.

Single sign-on is a property of the pack. The profile field exists and all three packs start with `none`. For `aws` it needs a trust in the owner's account, and there the notice is the exception. For the first cloud nobody has yet read whether its console accepts an identity provider.

### 6. Names

| Kind | Name | Meaning |
|---|---|---|
| Create request, deployment record | `cloudCredentialShared` (true, false, absent) | Absent reads as true |
| C5 key | `CLOUD_CREDENTIAL_SHARED` (`true`, `false`; default `true`) | The mark in the variables document |
| C5 key | `CLOUD_ACCESS_KEYS_URL` (https address; default empty: the profile's) | The access key page of a cloud whose console address belongs to the installation |
| C5 key | `CLOUD_CONSOLE_SIGN_IN_URL` (https address; default empty) | The address that opens that page through single sign-on |
| C5 key | `CLOUD_CREDENTIAL_MODE` | Values unchanged; `supplied` has the meaning of decision 1 |
| Profile | `spec.identity.ownKey.api` (`caller`, `none`), `.keysPerIdentity`, `.keyIdField` | Whether the calling identity can make a key of its own. `aws`: `caller`; the others: `none` |
| Profile | `spec.identity.console.accessKeysURL`, `.signIn` (`none`, `saml`, `oidc`), `.steps` | What the notice shows |
| Adapter | interface `OwnKeyManager`; verbs `own-key-inspect`, `own-key-make`, `own-key-disable`, `own-key-enable`, `own-key-delete` of `provider-identity` | Present exactly when `ownKey.api` is `caller`. It does not mint identities, so `identity.mode` stays `supplied` |
| Secret store, `.../sovereign` | `origin` (`creation`, `replaced`, `owner`), `shared` | Beside `credentials`, `keyId`, `mode`, `storedAt` |
| Status ConfigMap | `cloudKey.state` (`first`, `replacing`, `settled`, `notice`), `cloudKey.step`, `cloudKey.shared`, `cloudKey.notice`, `cloudKey.attempts`, `cloudKey.nextAttemptAt`, `cloudKey.replacedAt`, `cloudKey.firstKeyEndedAt` | `cloudKey.notice` is a JSON object: `reason`, `provider`, `fields`, `keyIdEnd`, `since`, `checkedAt`, `detail` |
| Notice reasons | `shared-key`, `no-api`, `unsuitable-identity`, `right-missing`, `limit-reached`, `unconfirmed-key`, `new-key-refused`, `reader-held`, `still-used`, `end-refused`, `first-key-still-valid` | |
| Routes (C9) | `PUT /api/v1/sovereign/cloud-key`, `POST /api/v1/sovereign/cloud-key/check` | Owner only. Each writes at most the key at `sovereign-next` and starts one Job from the CronJob. Reading is `GET /api/v1/sovereign/cloud-key` |
| Job, command | CronJob `catalyst/cloud-key-replacement`; `sovereign-ops rotate-credential --first`; `sovereign-ops roll-storage-nodes` | |
| Finalise | query parameter `credential=adopted`; tombstone `credentialAdopted`; report `operatorCredentialSame` | |
| Events (C3) | No new subject. Audit types `cloud-key-entered`, `cloud-key-check-requested` on `catalyst.audit.recorded.v1` | |

`sovereign-ops` performs the replacement and reads back: the probe of each key, the fingerprint and the roll of every reader, the plan of the base, the time of last use, and the refusal of the first key.

### 7. What becomes of today's pieces

- `PUT /api/v1/sovereign/cutover/own-cloud-key` stays for one release as a second address of the new route. It is no longer refused as `not-requested` once the cutover is complete.
- The form is reused in the notice. The card's text "Waiting for you" goes.
- `ownerWait`, `ownerWaitStep`, `ownerKeyRequest` and their four reasons are no longer written. The engine still reads them for one release, so that a cutover that waits at the upgrade goes on at the next run.
- The runbook section on the two acts becomes the section on the notice. The hand procedures for the disk driver and the snapshots stay as a way out when the command names a node.

### 8. The gate

| Check | It fails when |
|---|---|
| SOV-G02, extended | the status of the run ever shows `ownerWait`; a unit test beside it fails when a cutover step can return a wait for the owner |
| SOV-G05, changed | a place of the parent is not empty. It no longer relies on the first key being refused |
| SOV-G13, changed | on a pack with `ownKey.api: caller` and a key that is not shared, the rotation does not succeed; on any other, `cloudKey.notice` is missing or a Job has failed |
| SOV-G20, new: the Sovereign replaces its own cloud key | `cloudKey.replacedAt` is missing, a reader is on the old key, or the cloud still accepts the first key. The gate makes a user of its own with one key and the rights above, creates the Sovereign with `cloudCredentialShared: false`, and removes the user at the end |
| SOV-G21, new: a shared key is kept | on a Sovereign marked shared, or without a mark, the number or the state of the keys changed, or the first key is not accepted, two hours after the cutover |

The failure points of the saga are proven by unit tests that stop the run after each step and start it again against a stand-in of the cloud.

## Alternatives rejected

- **Keep the two acts and explain them better.** The chain would still end only when a person comes.
- **Replace the key during the cutover.** A slow roll or a missing right would hold the cutover, which is the fault this record removes.
- **Trust that a key is not shared when nothing says so.** The error would stop other installations and cannot be undone. The opposite error costs one notice.
- **Ask the cloud whether the key is shared.** The time of last use shows a use, never its absence. It is a second guard, not the mark.
- **Delete the first key without the inactive state.** It saves half an hour and removes the only way back.
- **Let the parent replace the key.** It would know the new key as well.
- **Mint an identity on `aws`.** It needs the right to create users and to give them rights, far more than a key of its own.

**Patterns.** Saga with orchestration and compensations; the pivot transaction is step 10. Level-triggered reconciliation; idempotent retries with exponential backoff and jitter; one writer by Lease. Consistency before availability for the end of the key: when a state cannot be read, nothing is ended. Least privilege: the rights are those on the caller's own keys. The trust boundary is the console's route: its input is checked there and nowhere inside. Graceful degradation to a notice. Anti-corruption layer: the pack's adapter.

**Threats of the new surface (STRIDE).**

| Threat | Answer |
|---|---|
| Spoofing: somebody else enters a key | Owner role only, five calls a minute, and the key must pass a probe and a plan of this Sovereign's base, so a key of another account changes nothing |
| Tampering: the mark is changed to `false` | No route does it; two places are read, and either one saying shared wins |
| Repudiation | One audit event for each call; each step of the saga is in the status |
| Information disclosure | The routes cannot read the store. No answer, log, event or status holds a value; of a key id only the last four characters are shown. The addresses in the notice must be https and come from the pack or the variables document, never from a request |
| Denial of service: the key is ended while in use | The order of decision 3, the quiet hour and the inactive state |
| Elevation of privilege: the right to make keys | It is limited to the caller itself. Whoever holds the key could already act as that user |

## Consequences

- A Sovereign becomes independent without a person, on every pack.
- On `aws` with a key of its own, the parent's knowledge of the key is worth nothing about two hours after the cutover. On the other packs and for a shared key it stays valid until the owner acts. The console says this, and "independent" does not claim more.
- The first key must carry the right to manage its own keys, or the Sovereign shows a notice. The list of rights in the pack's README grows by six actions.
- Existing Sovereigns get the notice after their upgrade and no automatic replacement, because they carry no mark.
- The nodes of the first cloud are emptied one after the other when a new key is entered. Applications with a single replica restart once.
- On a Sovereign on two clouds the replacement covers the key of its first cloud. For the key at the second cloud the notice is shown until the readers there are listed and proven.
- An identity whose key was used elsewhere without the mark is protected only by the time of last use and the inactive state. A use less often than once in the hour of quiet is not seen before the key is switched off, and a use after the 30 minutes fails for good.

## Shipped via

Three packages that can be built at the same time; each merges alone without changing what the others rely on:

- **A: decisions 1 and 2**, with the mark's way from the request to the status and SOV-G02 and SOV-G05.
- **B: decisions 3 and 4**, with the adapter of `aws`, the two node procedures and SOV-G13, SOV-G20 and SOV-G21. Without A's mark it reads "shared" and does nothing.
- **C: decision 5**, with the routes, the notice and the tick in the create form. Without B it shows nothing.
