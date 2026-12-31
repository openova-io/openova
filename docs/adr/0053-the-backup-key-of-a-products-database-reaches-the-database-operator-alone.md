# ADR-0053 — The backup key of a product's database reaches the database operator alone

Status: Accepted
Date: 2026-12-31

Written by work package SEC-631. It adds the databases of products to [ADR-0036](0036-backup-and-restore.md), which covers the platform's own, and one exception to [ADR-0018](0018-secrets-and-key-management.md): one tier of `mounted/` is read by External Secrets. Nothing else of either record changes.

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
7. **The end of the order.** Removing the Application removes the key, its binding and the Secret, and keeps the bucket. The bucket goes when the Organization is removed.

An installed database keeps the archive it has. Nothing of this record moves an archive: the entry is read when an Application is created.

## Why this way

- *Least privilege per workload*: the limit is set at the store, by the identity that signs in, and not by a name in a chart.
- *Anti-corruption layer*: a chart keeps the values it has; the controller translates the binding into them.
- *Smallest blast radius*: one login per bucket, one bucket per database.

What it does not cover: a service account that an Organization gives the right to read Secret objects in its namespace reads this one too. Kubernetes has no finer limit than the name. The platform gives no product's account that right. The charts of the catalog are trusted; the service accounts their Pods run as are not.

## Alternatives

- The key as a file in the database's Pod: the operator offers no such field.
- A path of the database's own service account, `sa/<cluster>/`: a Pod of the namespace can be created with that service account, and the instance manager still needs the Secret.
- The key of the Sovereign's bucket, copied into the namespace: it opens the backups of every other database.
- The chart renders the ExternalSecret: each chart would repeat it, and a chart would then choose the path that is read.

## Consequences

- An Application created without the entry has no backup of its database until it orders one. The instance of `bp-postgres` that the console creates as the back end of another Application orders none by itself.
- While the API is newer than the chart of the in-cluster bucket, a new backup waits: that release refuses the document, keeps its state and is tried again after the kit has updated it.
- The restore is described in `docs/RUNBOOKS.md` §2.30.
