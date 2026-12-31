# ADR-0053 — The backup key of a product's database reaches the database operator alone

Status: Accepted
Date: 2026-12-31

Written by work package SEC-631. It adds the databases of products to [ADR-0036](0036-backup-and-restore.md), which covers the platform's own, and one exception to [ADR-0018](0018-secrets-and-trust.md): one tier of `mounted/` is read by External Secrets. Nothing else of either record changes.

The title names the delivery: the platform hands the key to the database operator and to no Pod of the product. It does not say that nobody else can read it. Who can is listed under "Who can read the key".

## Context

- A product that brings its own database had no way to order a bucket for the backup of it. A bucket ordered as object storage gets its binding at `mounted/<namespace>/shared/`, which every service account of the namespace reads. So the product would hold the key of its own backup, and a fault in the product could remove the copy together with the data.
- CloudNativePG takes an object-store login only as a reference to a Secret object in the namespace of the Cluster.
- The shared instance of the managed bucket is written once and stays on its chart version until somebody updates it.

## Decision

1. **The order.** An entry of a Blueprint's `spec.requires` with capability `object-storage` may carry `backupOf: <database>`, the name of the CloudNativePG Cluster the chart brings. A Blueprint has at most one such entry. No other capability takes it.
2. **The path.** The binding of such a bucket lies at `mounted/<namespace>/backup/binding-<alias>/e<epoch>`. Policy `workload` does not open `backup/` to any service account. Policy `eso-ns` opens `<namespace>/backup/*` to service account `eso-reader` of the same namespace, for reading. The producers of a bucket may write there and never read.
3. **The one Secret.** The application controller writes, beside the release, one ExternalSecret `<release>-backup-store` that reads through SecretStore `openbao-backup` of the Organization's namespace. Its Secret is register entry `organization-database-backup-store`, class K. Only two parties name it: the backup section of the database, and the release, which takes the bucket and the endpoint (never the login) through `valuesFrom`. Flux does not try a release whose `valuesFrom` has no Secret yet, so the database archives from its first segment and no install try is used up.
4. **One shape of values.** A chart with a `backupOf` entry takes the top-level block `backup` that `bp-postgres` has: `schedule`, `retentionPolicy`, `region`, `objectStore.{bucket,endpoint,secretName}`. The controller sets the region and the object store. The layout below the bucket is that of ADR-0036 B1.
5. **Outside the cluster where the cloud offers it.** An order that names no implementation gets the `cloud-native` one when the Sovereign offers it and the sovereign-admin leaves the choice open. A backup in a bucket inside the cluster is said to be one in the status message of the Application.
6. **An older shared instance** of the managed bucket gets every Context but the backup's, and the order is answered with the reason. Its chart would refuse the whole document and stop the Contexts of every Organization.
7. **The end of the order.** Removing the Application removes the binding from the secret store and, with the ExternalSecret, the Secret. What happens to the key at the object store depends on the bucket:
   - *In the cluster* (`bp-object-bucket`): the key and its user are deleted, and the bucket and its objects are kept. When the Organization is removed, the bucket is deleted with its objects.
   - *At the cloud* (`bp-object-bucket-managed`), the kind that point 5 prefers: the cloud refuses to delete a bucket that holds an object. So the bucket, its objects, its user and **its key stay, and the key stays valid** for this one bucket, to read, write and delete. It also stays in the encrypted state of the bucket's Workspace. The delete is finished once somebody has emptied the bucket; then the bucket, the key and the user go together. An empty bucket goes at once with its key and its user. The removal of the Organization changes none of this: it names the bucket as still standing until it is gone.

An installed database keeps the archive it has. Nothing of this record moves an archive: the entry is read when an Application is created.

## Why this way

- *Least privilege per workload*: the limit is set at the store, by the identity that signs in, and not by a name in a chart.
- *Anti-corruption layer*: a chart keeps the values it has; the controller translates the binding into them.
- *Smallest blast radius*: one login per bucket, one bucket per database. The login can delete the archive it writes, because the removal of old backups needs that.

## Who can read the key

**In the secret store**: `eso-reader` of the same namespace, and no other account that a policy of the platform names. The role that Pods sign in with, `workload`, is refused, in the same namespace and in every other one. Whoever may create an ExternalSecret in the namespace can have `eso-reader` copy the key into a second Secret there; the admission rule refuses the path of another namespace.

**Through the Kubernetes API**, from the Secret `<release>-backup-store` in the Organization's namespace:

| Reader | Why it can |
|---|---|
| The database operator, and the service account it makes for the database's own Pods | They write the archive and the copies. This is the purpose |
| Service account `kagent-controller` of the Organization's agent runtime, where it is installed | Its Role `kagent-reconciliation-role` has get, list and watch on every Secret of the namespace, because its informers watch them (`platform/kagent/chart/templates/rbac.yaml`) |
| Members of tier `admin` and `owner` in the namespace | Their role holds every right on Secrets (`platform/crossplane-claims/chart/values.yaml`) |
| A member who may act as one of the accounts above | Tier `operator` may make a token for a service account of the namespace; tier `developer` may open a shell in a Pod, and acts there with the Pod's account |
| Every party that may create a Pod in the namespace, or choose the values of a chart there | A Pod can mount any Secret of its namespace by name, and no admission rule refuses this one. The exception register is a list that a guard and a gate check read, not a lock |
| Service account `provisioning` of the platform, the platform's controllers and the sovereign-admin | Their rights reach over the namespaces |

The service account of a product's Pod has no right to the Secret unless its chart or the Organization gives it one. Another Organization has none.

**Why this is accepted.** The operator takes nothing but a Secret in this namespace, and Kubernetes has no finer limit than the name of a Secret. All of these readers belong to the same Organization or to the platform, and the key opens one bucket, which holds nothing but the copy of one database of that Organization. So the record protects the copy from a fault in the product's own Pods. It does not protect it from the agent runtime's controller, from an admin of the Organization, or from a chart that names the Secret. The charts of the catalog are trusted; the service accounts their Pods run as are not.

## Open

Neither of these is built. Each is a task of its own.

1. **End the key of a cloud bucket when its order is removed**, while the bucket and its objects stay (decision 7). Until then the key ends only with the bucket.
2. **Fewer readers of the Secrets of an Organization's namespace**: the agent runtime's controller reads the Secrets it needs by name instead of all of them, and an admission rule refuses a Pod that names a `<release>-backup-store` Secret. Until then every reader of the table above keeps its access.

## Alternatives

- The key as a file in the database's Pod: the operator offers no such field.
- A path of the database's own service account, `sa/<cluster>/`: a Pod of the namespace can be created with that service account, and the instance manager still needs the Secret.
- The key of the Sovereign's bucket, copied into the namespace: it opens the backups of every other database.
- The chart renders the ExternalSecret: each chart would repeat it, and a chart would then choose the path that is read.

## Consequences

- An Application created without the entry has no backup of its database until it orders one. The instance of `bp-postgres` that the console creates as the back end of another Application orders none by itself.
- While the API is newer than the chart of the in-cluster bucket, a new backup waits: that release refuses the document, keeps its state and is tried again after the kit has updated it.
- The restore is described in `docs/RUNBOOKS.md` §2.30.
