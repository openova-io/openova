# ADR-0048 — The registry of a multi-region Sovereign is region-local

Status: Accepted
Date: 2026-12-27
Superseded in part by: [ADR-0086](0086-the-registry-of-an-added-region-is-filled-from-the-writer-region.md), for a region added after the hand-over: it always has a registry of its own (the last sentence of decision 2), its pins stand once that registry is filled (decision 3), and its administrator's password and token key are its own.

## Context

- The documents say that each region runs its own registry: [ADR-0012](0012-dragonfly-p2p-registry-cutover.md) ("each region reads its own"), `docs/ARCHITECTURE.md` and the header of the second region's pre-warm. The code said something else since #5406 and #5412: the registries of both regions shared one database (`shared-pg-mesh-rw`) and one session store (`harbor-redis-mesh`), and the README of `bp-harbor` explained why that is safe: "one bucket, written by both regions".
- On two clouds there is no such bucket. Each provider module creates the bucket of its own region and hands its own access to its own cluster. One database then describes two stores. An artifact that one region cached exists for the other region in the database and not in its bucket.
- Measured on a two-region installation across two clouds: vulnerability scans in both regions ended with `MANIFEST_UNKNOWN` for the vulnerability database (594 times in one region, 410 in the other), and one digest was served by one region and unknown to the other.
- Requests also crossed between the regions. The public name of the registry, `registry.<zone>`, had no record of its own, so the wildcard record of the zone answered it with the addresses of every region. A Pod or a node could reach either registry.
- The pull path of a region must not depend on another region: after the sovereignty cutover the nodes pull from this registry, also while the other region is down.

## Decision

1. **Each region keeps its own registry.** The first region's Harbor keeps its database on `shared-pg`. The Harbor of every further region has its own PostgreSQL cluster (`harbor-pg` in the namespace `harbor`), its own session store and its own path in its object store (`regions/<region label>`), so that two registries never share blobs, also where one cloud gives both regions one bucket. No Service of a registry is global.
2. **One value, fixed at installation, turns this on.** `SOVEREIGN_REGISTRY_PER_REGION` is `true` in the first-boot data of every region of an installation that starts with more than one region. The parent, which later writes the cross-region hosts, leaves the registry's database and session store alone where it reads that value. A region that is added later takes the value of the installation it joins.
3. **The name stays one name and resolves to the region's own registry.** `registry.<zone>` is the same in every region.
   - *Pods:* the registry's chart writes a CoreDNS entry in every region that answers the name with the addresses of the region's own gateway.
   - *Nodes:* a node asks the resolver of its cloud and never CoreDNS. A DaemonSet of the same chart keeps one line in the node's `/etc/hosts` with an address of the region's own gateway. It watches the one Service and changes the line when the address changes.
   - *Outside:* the zone holds a record for the name that answers the writer region alone.
4. **The address is the load balancer address of the gateway's Service, never its ClusterIP.** The gateway listens on the host network, so the ClusterIP has the backend `127.0.0.1` and answers only on a node that carries the gateway. Measured: a Pod on such a node was answered five times of five, a Pod on another node never. The two pins of the cutover (step `harbor-prewarm`, first region and further regions) wrote the ClusterIP; they now share one function that waits for the load balancer address, fails when there is none, and is proved from a Pod that prefers a node without the gateway.
5. **A network policy that admits the registry by its name admits the gateway's nodes too.** Cilium never matches the address of a cluster node by a DNS name. The policies of the scan operator and of the machine operations therefore also admit the entities `host` and `remote-node`, on TCP 443 only.
6. **New installations only.** Without the value everything renders as before.

**Why not a name of its own for each region.** It would make a node's lookup right without a hosts entry, and rule 5 would not be needed. But one provider cannot reach a region's public address from inside that region (ADR-0012), so that name would need the same pins there. It would also give the second region another external URL and token realm, another sign-in redirect, other chart repository addresses and other cutover steps, and an image reference written in one region would not be valid in the other. The hosts entry has a smaller effect: it changes how one name resolves and nothing that is named by it.

**Why not a hosts entry in the first-boot data.** The addresses of the gateway do not exist when a machine starts for the first time, so the first-boot data has none to write. One exception exists already: a Huawei worker writes a hosts line for the registry from public DNS when it finds a record. That record holds the writer region's address only, so a worker of a further region that joins then begins at the first region's registry until the DaemonSet replaces the line.

**Patterns.** Availability and partition tolerance are chosen over consistency between the regions (CAP: AP; PACELC: latency over consistency). The registry of a further region is a read model of the release: the pre-warm of the cutover and `release-sync` fill it, each region from the origin or from the release, and nothing replicates between the databases. The blast radius of a lost database, bucket or region is one region. The pins are level-triggered: they follow the state of one Service.

## Consequences

- **The certificate does not change.** One name, the same wildcard certificate in every region.
- **The cutover's change of the container runtime does not change.** The mirror file of a node names the same host as before. Step `registry-pivot` writes the same hosts line in the same form. When its rollback removes the line, the DaemonSet of the registry writes it again at the next change or renewed watch.
- **Before the first line stands** a node resolves the public record and reaches the writer region's registry. An image that is missing there comes from the origin, which stands behind the registry in the mirror file until the cutover.
- **The gateway needs addresses.** A load balancer that publishes only a host name gives the nodes no line and stops the cutover's pin with an error.
- **Rule 5 admits every node of the cluster on 443,** not only the nodes of the gateway: Cilium has no narrower entity. The nodes offer nothing on 443 but the gateway and, on control planes, possibly the API server, which authenticates on its own.
- **Projects, robots and scan results exist once per region.** The first-boot Jobs of the chart create them in each region. The administrator's password and the token key stay the same in every region.
- **An image that somebody pushes by hand into one registry is in that registry alone.** After a planned change of the writer region the public name leads to the other registry, which holds the release and what its own region has used, not such an image. Who needs it in both regions pushes it to both or lets it come through a proxy project.
- **An existing installation keeps what it has,** the fault included. Changing its value by hand is not an upgrade: the Jobs that create projects, robots and the login of `release-sync` run once per version of their input, and a changed database is no such input, so they do not run again by themselves. The repaired pins of the cutover and rule 5 reach every installation.
- **An installation that starts with one region and gets a second one later** has no value, and its second region gets the shared layout.
- The second region runs one more PostgreSQL cluster. Its archive goes to a path of its own.
- These sentences are replaced: the section on several regions in `platform/harbor/README.md`, the comments of bootstrap-kit slot 19 and of `follower-registry-pivot.sh`, and the tests of the three provider modules that asked for one database in both regions.
