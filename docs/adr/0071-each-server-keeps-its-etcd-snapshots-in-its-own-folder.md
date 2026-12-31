# ADR-0071 — Each control-plane server keeps its etcd snapshots in its own folder of the bucket

Status: Accepted
Date: 2026-12-31
Supersedes: ADR-0036 in part: the path `etcd/<region>/` in the etcd row of decision B1. The schedule, the count of five for each server and every other decision stay in force.

Amended: 2027-01-01, the section at the end: the snapshots of a server that is gone are removed after 30 days.

Written by work package SOV-698. ADR-0036 B8 asks for a new decision record when a path of B1 changes.

## Context

- ADR-0036 B1 decides that the object store keeps the 5 newest etcd snapshots **of each server**. It also puts all servers of a region into one folder, `etcd/<region>/`.
- K3s cannot do both. After an upload it lists its folder with the name prefix `etcd-snapshot`, sorts what it finds by time and removes all but the newest five (K3s v1.35.10, `pkg/etcd/s3/s3.go`, `SnapshotRetention`). The name of the server is in the file name and plays no part.
- So a region with three servers keeps five snapshots in all, one or two of each server, and each server removes those of the others. A region with one server is not affected.

## Decision

1. **The path.** A control-plane server uploads to `etcd/<region>/<node>/`. `<node>` is the name of its Kubernetes node. The slash ends the name, so `cp-1` never matches `cp-10`.
2. **Who writes it.** First boot does, before K3s starts for the first time: user data is the same on every server of a region and names `etcd/<region>`, and the server adds its own name. The folder is in the K3s configuration file of ADR-0036 B3, not on the command line, because the snapshot command, the follower of the cloud key and the drill FND-G16 read that file.
3. **The drill reads both places.** FND-G16 restores the newest scheduled snapshot of the region, whether it lies in the folder of a server or directly in `etcd/<region>/`.
4. **A standing server is not changed.** Its user data is never applied again. It keeps the shared folder until it is replaced, or until the sovereign-admin changes its file by hand (`docs/RUNBOOKS.md`, "Where the etcd snapshots lie").
5. **The rights of the key.** List under `etcd/<region>/`; read, write and delete under `etcd/<region>/<node>/`, with `.metadata/` below it. The bucket's key pair has these today. No right is added.

## Consequences

- A region with three servers holds 15 scheduled snapshots instead of 5, after the fifth round, within three days. Each is a full copy of the same store, so the bucket holds three times as much for etcd.
- **The first run in a new folder removes nothing.** It counts only that folder: none from before and one new, 1 of 5. The first removal is at the server's sixth upload and takes the server's own oldest.
- The snapshots directly under `etcd/<region>/` stay once no server names that folder any more, and a server that is gone leaves its last five. Nothing removes them by itself. A rule that expires backups by age would also remove the last copy of a region whose uploads have stopped, so it needs a decision of its own.
- A region where some servers still name the shared folder goes on counting five over those servers.

## Alternatives rejected

- **A larger count in the shared folder.** Five times the number of servers is right only while every server uploads: a server that uploads more often, or is replaced, still pushes out the others.
- **A snapshot name for each server, `--etcd-snapshot-name`.** K3s counts by a name prefix, so `cp-1` would count and remove those of `cp-10`.
- **A clean-up of our own.** A second writer that deletes backups, for what a folder already gives.

## Amended 2027-01-01

Work package SOV-735. This replaces two sentences of the Consequences, "Nothing removes them by itself" and that a rule "needs a decision of its own": this is that decision. It also takes back the third rejected alternative in one point: K3s prunes only the folder of a server that runs, so for the folder of a server that is gone there is no first writer whose work a clean-up would double.

**The rule.** A region removes the folder `etcd/<region>/<node>/` of a control-plane server that is gone, and the older files directly in `etcd/<region>/`, 30 days after the newest snapshot in it: as long as the backups of the databases are kept (ADR-0036). It never removes the last usable copy of the region.

1. **Who acts.** The node timer `etcd-snapshot-key.timer` (00:30 and 12:30) of one server: the first by name among the control-plane nodes that are Ready. It uses the bucket's key pair of the node's own file. No right, no Secret and no workload is added. The key of one region has no part in another region's folder.
2. **Gone** means that no node of that whole name is in the node list, whatever its role. A node that is `NotReady` is there.
3. **What must hold for every snapshot of the folder**, or the whole folder stays: it was taken after the region's `kube-system` namespace was created, so the only copy of a state from before a rebuild is never removed; and the storage's note on it (`k3s-cluster-id`, which K3s writes at the upload) names this cluster, so the copy of another store is never removed.
4. **What must hold for the region**, or everything stays: the newest snapshot in the own folder of a server that is there is less than 24 hours old, is of this cluster, and is read from the bucket to its end with its checksum. An older one is not tried in its place.
5. **The files directly in the region's folder** stay also while one control-plane server has no snapshot of the last 24 hours in its own folder: they may be its only ones.
6. **Two looks.** After the reading of rule 4 the node list and the listing are read again. If the decision is another one, nothing is removed in that run. A call that fails, or a page of a listing that is missing, ends the run before the first removal.
7. **How.** One delete for one exact key that the listing named, the oldest first. The program has no call that deletes by a prefix and refuses a key that ends with a slash. An object that is not a snapshot of that folder's server stays.
8. **The status** is the annotation `catalyst.openova.io/etcd-snapshot-cleanup` of the server that acted: the time, what was removed, what stays and why. When rule 4 fails or a call fails, the timer's service ends as failed too.

**Consequences.**

- What is removed was proved by a checksum, not by a restore. The restore of the region's newest snapshot stays the work of FND-G16.
- For 30 days after its last upload a server that is gone can be restored from its own folder. Whoever needs its snapshots longer copies them to another place before.
- A server has the timer from its first boot when its machine image carries the program, and otherwise from the first change of the bucket's key by the Plan `etcd-snapshot-key`. In a region where neither has happened nothing is removed, and the steps in `docs/RUNBOOKS.md` are the way.
- A region with one server whose uploads have stopped removes nothing, for as long as that lasts.

**Alternatives rejected.**

- **An expiry rule of the object store.** It counts age only, and would remove the last copy of a region whose uploads have stopped.
- **`k3s etcd-snapshot delete` as the way to delete.** It also removes a local file of the same name on the disk of the server that runs it.
