# ADR-0086 — The registry of a region added after the hand-over is filled from the writer region

Status: Accepted
Date: 2027-01-02

## Context

- [ADR-0048](0048-the-registry-of-a-multi-region-sovereign-is-region-local.md) gives each region a registry of its own. At an installation the cutover fills each of them (step `harbor-prewarm`) before the nodes are led to it.
- A region added after the cutover has no cutover of its own, and its Sovereign has no outside address any more. Its registry begins empty. The two pins of ADR-0048 would lead its nodes and Pods to that empty registry, and no image would start.
- `release-sync` copies releases in every region, but on an independent Sovereign it had no origin: it checked its own registry and copied nothing.
- A Sovereign that began with one region has no value for `SOVEREIGN_REGISTRY_PER_REGION`, and no document of a second region from which a new one could be made.
- Both registries have one name, `registry.<zone>`, and outside the pins that name resolves to the writer region.

## Decision

1. **Every region added after the hand-over has its own registry,** whatever layout the Sovereign began with. Its Git document and its first boot say `SOVEREIGN_REGISTRY_PER_REGION` and `SOVEREIGN_REGISTRY_FILL`. The regions that stand keep what they have. This replaces the last sentence of decision 2 of ADR-0048 and its consequence about an installation that gets a second region later.
2. **Until that registry is filled, the region pulls from the writer region.** Neither pin is rendered, so nodes and Pods resolve the name as the outside does. They hold the writer region's pull login from their first boot.
3. **`release-sync` fills it.** It runs every ten minutes there. It reads the running release from the writer region by the name, and writes it to the region's own registry by the load balancer address of the region's own gateway. The certificate is checked against the same name in both cases. Every artifact is then read back by its digest.
4. **The switch follows the read-back.** Only after it does `release-sync` write the mark, `crossRegion.filled: true` in the ConfigMap `flux-system/registry-filled`. Slot 19 reads it, and the chart renders both pins. A copy that fails or is cut leaves the region where it was.
5. **Later releases come from the writer region in the same way.**
6. **One login is valid in both registries.** They have one name, so a node can hold one login for them. The added region's Job sets the secret of its own pull robot to the writer region's. The robot that writes is the region's own; in such a region it may push to every project, because the whole release goes through it.
7. **The administrator's password and the token key of that registry are its own.** At an installation they come from the first region over the mesh and from the parent. An added region has no parent, and its registry shares no session and no token with another. This replaces the sentence of ADR-0048 that both are the same in every region, for an added region alone.

**Why this and not a copy before the machines are made.** The registry to be filled runs in the region itself: before its machines are made there is nothing to copy into. Holding the machines back would need a registry outside the region.

**Why not one shared registry.** It is the layout ADR-0048 left, and a region would depend on another one for every pull.

**Why not a second program.** `release-sync` already has the copy, the check by digest, the schedule and the login for writing. What was missing was an origin.

**Patterns.** The registry of the region is a read model of the release, filled by an idempotent, level-triggered copy: each run begins from what is there. The mark is a one-way gate, written after the read-back. During the copy availability is chosen over independence from the writer region (CAP: AP); from the mark on the region depends on itself.

## Consequences

- **While the copy runs the added region depends on the writer region** for images. If the writer is away in that time, a Pod whose image is not on its node waits.
- **Nothing is pulled from outside the Sovereign** in any of these steps.
- **The login for the writer region is given once, at the first boot.** When the writer region makes its pull robot anew, or the role of writer moves, `cloud-key-replacement` renews it in a region whose kubeconfig the first region holds. It does not hold the one of a region added after the cutover. Images that are on the nodes or in the filled registry are not affected; a later release is not copied until the login is renewed.
- **The own registry needs the rest of the region's kit** (certificate, secret store, database). If one of these does not come up, no mark is written and the region stays at the writer region's registry, which is the Sovereign's own.
- **A registry does not ask for a known login where a project is public.** Measured on the pinned version: an unknown name, or a known one with a wrong secret, still gets a pull token for a public project, and none for a private one. The image projects are public. The login matters for the private ones.
- **A second region of a Sovereign that began with one region** is a region with a cluster and a registry of its own. The first region's databases and its Git server are not replicated to it by adding it.
