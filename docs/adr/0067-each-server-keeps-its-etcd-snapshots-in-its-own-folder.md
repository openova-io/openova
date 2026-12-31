# ADR-0067 — Each control-plane server keeps its etcd snapshots in its own folder of the bucket

Status: Accepted
Date: 2026-12-31
Supersedes: ADR-0036 in part: the path `etcd/<region>/` in the etcd row of decision B1. The schedule, the count of five for each server and every other decision stay in force.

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
