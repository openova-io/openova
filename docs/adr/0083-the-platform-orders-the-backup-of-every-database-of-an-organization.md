# ADR-0083 — The platform orders the backup of every database of an Organization

Status: Accepted
Date: 2027-01-02

Written by work package SOV-689. It completes [ADR-0053](0053-the-backup-key-of-a-products-database-reaches-the-database-operator-alone.md), which made the order possible, and replaces two sentences of it: the closing paragraph of its point 7 and the first line of its consequences. The layout of an archive stays that of [ADR-0036](0036-backup-and-restore.md).

## Context

- A Blueprint could order a bucket for the backup of its own database, but somebody had to put the entry into the request. Who did not know of it had a database without a backup.
- The charts of the workflow engine and of a website bring a database and took its archive from values that no order sets.
- The agent runtime of an Organization brings a database too. The platform installs that runtime itself, so there is no Application whose order could carry the bucket.
- The namespace of an Organization is closed for outgoing traffic but for what a policy opens. No policy opened the way from a database to the store of its backup.

## Decision

1. **The platform orders it.** Every route that writes an Application reads `spec.requires` of its Blueprint. An entry with `backupOf` becomes a binding in the Application's file, in the same commit. Nothing is asked of the person. The place of the bucket follows point 5 of ADR-0053: outside the cluster where the Sovereign offers it.
2. **A choice that is there stays.** A request that carries the binding, or values that name a bucket (`backup.objectStore.bucket`), is left as it is.
3. **No object store, no refusal.** Where the entry is optional and the Sovereign offers no object storage, the Application is installed without a backup, and the log says so. A catalogue that does not answer is a refusal: a database is not created without a backup by accident.
4. **An installed Application** gets the order with its next update to a version whose Blueprint has the entry. It is not done by itself in between, because a database restarts when it begins to archive.
5. **A shared instance of the cloud's buckets that is too old** for such a binding is passed over: the order goes to the bucket in the cluster, and the log names the instance to update.
6. **The database of the agent runtime** has its bucket in the object store of the cluster. The path of its binding is a function of the Organization's namespace and identity, so the API, which orders the bucket, and the Organization controller, which delivers the login to the release, need no message between them (`core/controllers/pkg/orgruntime`). The alias `agent-runtime-backup` is the platform's, and an Application's binding with it is refused. An Organization made again under an old name has another identity, so it never gets the login of the one before it. The release takes bucket and endpoint as optional values: the runtime starts where the bucket is not there yet, and archives from the moment it is.
7. **The way to the store.** The policy `allow-database-archive` of an Organization's namespace lets the Pods of its databases, and no other Pod, reach the S3 gateway in the cluster and port 443 outside it. Connection pools and Pods that the Organization's vCluster syncs are left out.
8. **A list that stays empty.** The guard `cnpg-backup` refuses a chart with a database that neither a release of the kit nor an order of its Blueprint backs up, and a release made at run time without bucket, endpoint and region. Its list of exceptions is empty, and a test holds it there.

## The key of a website's media is ordered the same way (SEC-655)

The media of every website lie in one bucket, because the store copies that bucket between the regions. So a bucket for each website is not the answer there; a key for each website's part of it is.

1. An entry of `spec.requires` with `replicated: true` orders the key of `<namespace>/<Application>/` in that bucket. The routes order it as they order a backup, and points 2 to 4 above hold for it. An entry holds a backup or a part, never both.
2. `bp-object-bucket` makes the key in every region and writes it to the shared tier of the secret store. The chart takes the place from the consumer's name and accepts none from the entry. No other implementation offers a part.
3. The website mounts the key as files. The objects stay where they are, so an installed website moves with its next update and no picture is copied. Until then it reads as before.
4. Values that put the media elsewhere than where the key opens fail the render.

The objects of a removed Application stay in the bucket, like the bucket of a backup.

## Why this way

- *Desired state*: the order is in the Organization's repository like every other binding, and the controllers converge it. No job walks the databases.
- *One way*: the bucket, the login and the tier of the store are those of ADR-0053. No second key and no shared one: each database has a bucket and a login that opens it alone.
- *Graceful degradation*: an older part of the platform (a store, a shared instance) lowers where the copy lies, never whether the Application runs.
- *Idempotence*: a request that is repeated finds the binding and orders nothing; a section that could not be written is answered and written by the next update.

## Alternatives

- **The chart orders its own bucket.** It would need a right on the object store, or on the repository, in the Organization's namespace.
- **One bucket and one login for all databases of an Organization.** Each database could then delete the copies of the others.
- **A pass that updates every installed Application.** It restarts databases at an hour nobody chose.
- **A release of the bucket chart in each Organization for the agent runtime.** It would be a second way to the same bucket, with rights on the store in the Organization's namespace.

## Consequences

- An Application that was installed before its Blueprint had the entry has no backup until its next update.
- A backup in the cluster is lost with the cluster. The binding says so in its notice. This is always so for the agent runtime.
- The database of the agent runtime restarts once when its bucket appears. Its first base backup starts at once; nothing before it can be restored.
- The bucket and its objects outlive the Application (ADR-0053, point 7).
- How a database is brought back into an empty one: `docs/RUNBOOKS.md` §2.53.
