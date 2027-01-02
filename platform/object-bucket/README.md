# bp-object-bucket

The in-cluster implementation of the capability `object-storage`, contract `v1`
(`platform/_capabilities/object-storage.yaml`): one bucket on the Sovereign's own SeaweedFS for each
Context, each with its own access key that may act on that bucket only.

**Role in Catalyst.** A `data-service` Blueprint, `shareable`, `unlisted`. It is the default
implementation of `object-storage`. A consumer Blueprint declares
`requires: [{capability: object-storage, contract: v1, alias: <alias>}]`; the install API resolves the
requirement to this Blueprint, adds a Context entry to `spec.parameters.buckets` of its Application
and gives the consumer `spec.parameters.bindings.<alias>` (S4 and S7 of
[ADR-0020](../../docs/adr/0020-service-model-classes-and-capability-contracts.md); [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md)).

## What one Context gets

For each entry of `buckets` the chart runs one Job (`chart/files/context.sh`) in the SeaweedFS image:

1. It creates the bucket `<name>-<8 hex of sha256 of namespace/name/alias>` when it is absent (the
   digest also takes `consumer.organizationId`, the id an Organization gets once when it is made, so
   a second Organization of the same name never has the bucket name of the first), and sets its storage rule: one volume per growth (spike SVC-250 measured that a new bucket otherwise
   takes 7 of the kit's 30 volume slots), and a time to live of `retentionDays` when it is above 0.
   `fs.configure` rewrites the filer's whole rule file with no lock, so the Job reads its rule back
   after a pause and writes it again, up to 5 times, until the filer holds it. SeaweedFS takes a
   time to live of 1 to 255 days, so the render refuses a `retentionDays` above 255.
2. It enables versioning when `versioning` is true, and suspends it when it is false on a bucket
   that has it. With `objectLock: true` (needs `versioning: true`) it makes the bucket with S3 Object
   Lock and reads the lock back; a bucket without the lock fails the Job. A lock is given only when a
   bucket is made, so a locked bucket has its own name (the digest is of
   `namespace/name/alias/locked`): a Context that asks for the lock later gets a new bucket, and
   the old bucket is kept without a key. Raise the epoch `e<N>` of its `binding.path` in the same
   change, here and at the consumer: the consumer's Pods then roll to the new bucket's binding. At
   the same path they would read the old one until the Secrets Store driver's next hourly read.
   The Job takes two answers about the lock of a bucket, enabled and disabled, and only where the
   answer names that bucket. At any other answer, and when the read fails, it stops with the answer in
   its last line, makes no key and is started again; so does the Job of a second key (below).
3. It makes a SeaweedFS identity of the bucket's name with `Read`, `Write`, `List` and `Tagging` on
   that bucket only (with `objectLock: true` also `PutObjectRetention`, so the key may set the
   retention of its objects), with a fresh key, and writes the nine keys of the contract to the entry's
   `binding.path` in OpenBao, as the producer `binding` of bp-openbao, which may write and never read.
   A key whose binding already exists is kept, so a re-run never changes the key a consumer holds.
   Where a kept key of a Context with `objectLock: true` lacks `PutObjectRetention`, the run adds the
   action to it. An upgrade of bp-seaweedfs adds it as well, before its own components change
   (`platform/seaweedfs/README.md`, "Moving to another version").

An entry with `bucketOf: <alias>` and `writePrefix: <name>/` makes no bucket. It is a second key of
the bucket that the same consumer's Context `<alias>` makes: it reads the whole bucket and writes
only the keys under the prefix, so a program that only derives something from the objects cannot
change them. Where the bucket has an object lock, the key also holds `PutObjectRetention` on the keys
under the prefix and nowhere else; a kept key that lacks it gets it at the next run and stays the same
key. Its Job changes nothing on the bucket and is started again until the bucket is there.

An entry with `replicated: true` makes no bucket either. It is the key of the consumer's own part,
`<consumer.namespace>/<name>/`, of the bucket `seaweedfs.replicatedBucket`, which bp-seaweedfs makes in every
region and copies between them. The key reads, lists, writes and deletes the objects under that part and
nothing else; each region's Job makes that region's key. The chart names the part, never the entry. Removing
the entry deletes the key and the binding; the objects stay, also when the Organization is removed.

Removing an entry runs a pre-upgrade Job that deletes the identity and the binding and keeps the
bucket: the ConfigMap `<release>-contexts` goes on listing it (`kept`). When the Organization itself is
removed, its section is an empty map (`organizationContexts.<Organization>: {}`) and the Job deletes its
buckets with their objects, the kept ones too; a bucket with an object lock is never deleted. A bucket
that an uninstall kept before the list had `kept` is not in it: a sovereign-admin deletes it. The keys never become a Secret object; the platform's own administrator key is never used.

## Configuration

| Value | Default | Meaning |
|---|---|---|
| `buckets` | `[]` | The Context entries; written by the install API only |
| `seaweedfs.namespace` | `seaweedfs` | A release with a Context must run here |
| `seaweedfs.master`, `seaweedfs.filer` | the kit's services | What the Jobs' `weed shell` dials |
| `seaweedfs.s3Endpoint` | `http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333` | The binding's `endpoint` |
| `seaweedfs.replicatedBucket` | `replicated` | The bucket an entry with `replicated: true` has its part of |
| `seaweedfs.caBundle` | `""` | The binding's `ca.crt` |
| `openbao.role` | `producer-binding` | The producer identity the Jobs log in as |
| `serviceAccount` | `object-bucket` | The identity that role binds |

## Operational notes

- **One instance.** Spike SVC-250 recorded outcome 2: a key scoped to one bucket can be made only
  from the SeaweedFS namespace, so one instance runs there and Organizations reuse it (SVC-275 adds
  it to the kit).
- **Endpoint.** The kit's S3 gateway serves HTTP inside the cluster (slot 18, `s3.httpsPort: 0`).
  The contract allows `http` only for a service name of the cluster.
- **Regions.** A bucket lives in the SeaweedFS of the region its Job ran in; the contract does not
  replicate a bucket to another region. An entry with `replicated: true` keeps its objects in every region.
- **Uninstall.** Uninstalling the release removes no key and no binding; remove the entries first.
- **A Job that does not succeed.** It never gives up: the kubelet runs the script again after 10
  seconds, then later and later, 5 minutes at most, and each run may follow any other. So when the
  cause goes away (OpenBao was sealed, the filer restarted), the Job heals by itself. Its Pod's
  status and log hold the last line `OBJECT-BUCKET fail <context> <what>`, which names the cause. A
  changed Context, setting or script has a new Job name: Flux's upgrade makes the new Job and
  deletes the old one. The Job that removes an entry is a Helm hook and has 4 tries; when they
  fail, slot 63 tries the whole upgrade again without an end, 15 minutes apart at most.
- **Moving a consumer to another bucket.** The removal deletes the old key before the new binding is
  written. For the recordings bucket, end the open access sessions first: a session with stored
  chunks cannot be sealed in another bucket and closes with its recording `failed`.
- **Not yet enforced.** Until NET-163 enforces the SeaweedFS NetworkPolicy, any pod can reach the
  filer; when it does, its rules must keep this release's egress to OpenBao.
- Tests: `chart/tests/render.sh` (the render, and the script against stubs of `weed` and `curl`).
