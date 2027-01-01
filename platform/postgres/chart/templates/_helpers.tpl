{{/*
bp-postgres common helpers (ADR-0010, #3188).
*/}}

{{/* The data-instance (CNPG Cluster) name. */}}
{{- define "bp-postgres.instanceName" -}}
{{- default "postgres" .Values.instance.name -}}
{{- end -}}

{{/* The ConfigMap with the outbox query of the metrics exporter (event-outbox-queries.yaml). */}}
{{- define "bp-postgres.eventOutboxQueries" -}}
{{- printf "%s-event-outbox" (include "bp-postgres.instanceName" .) -}}
{{- end -}}

{{/* The namespace the Cluster + CNPG Secrets live in. */}}
{{- define "bp-postgres.namespace" -}}
{{- default .Release.Namespace .Values.instance.namespace -}}
{{- end -}}

{{/* Full CNPG image ref. */}}
{{- define "bp-postgres.imageRef" -}}
{{- printf "%s:%s" .Values.instance.imageName (.Values.instance.pgVersion | toString) -}}
{{- end -}}

{{/*
active-hot-standby cross-region split-side resolution (#3375 / #3571).

A 2-region Sovereign is two SEPARATE k3s clusters joined by Cilium
ClusterMesh — NOT one stretched cluster. In `active-hot-standby` mode the
data instance therefore renders the bp-cnpg-pair split-side shape: the
PRIMARY half lands on region-A's control plane, the REPLICA half on
region-B's. Each cluster applies the SAME HelmRelease and `topology.side`
(stamped from the per-region SOVEREIGN_REGION_ROLE substitute) selects
which half it renders.

`topology.side` value domain: primary|replica|secondary (secondary aliases
replica so the bootstrap-kit substitutes the cloud-init role verbatim).
Empty/unset → primary, so a singleton install (where the split never
applies) keeps the historical single-cluster behaviour. Any other value
fails the render. Mirrors bp-cnpg-pair's `cnpg-pair.side` helper exactly.
*/}}
{{- define "bp-postgres.side" -}}
{{- if (include "bp-postgres.contractActive" .) -}}
{{- include "bp-postgres.contractSide" . -}}
{{- else -}}
{{- $side := default "primary" .Values.topology.side -}}
{{- if eq $side "secondary" -}}
{{- $side = "replica" -}}
{{- end -}}
{{- if and (ne $side "primary") (ne $side "replica") -}}
{{- fail (printf "topology.side must be one of primary|replica|secondary — got %q" .Values.topology.side) -}}
{{- end -}}
{{- $side -}}
{{- end -}}
{{- end -}}

{{- define "bp-postgres.isReplicaSide" -}}
{{- if eq (include "bp-postgres.side" .) "replica" -}}true{{- end -}}
{{- end -}}

{{/*
Whether this install renders the active-hot-standby (cnpg-pair) shape.

TRUE when EITHER `topology.mode` is the literal `active-hot-standby` OR the
boolean `topology.crossRegion` is set — the bootstrap-kit slots wire
`topology.crossRegion` to ${SOVEREIGN_ENABLE_CNPG_PAIR:-false}, the SAME
post-mesh-confirm signal bp-cnpg-pair's `cnpgPair.enabled` rides (catalyst-api
patches it onto every region's Kustomization only after ClusterMesh is
established + the primary's replica-auth Secrets sync). This boolean seam lets
the slots flip the shared instances into the pair shape WITHOUT a second
catalyst-api flip-key (envsubst can substitute a plain true/false, but can't
turn the boolean into the `active-hot-standby` mode STRING — that needs tofu
template logic only available in cloud-init, and the cnpg-pair signal is a
RUNTIME catalyst-api patch, not a cloud-init substitute). Sprig-safe
`ne (toString …) "false"` so a literal `false` is honoured. Default false →
singleton, byte-identical to pre-0.2.0.
*/}}
{{- define "bp-postgres.activeHotStandby" -}}
{{- if or (include "bp-postgres.contractActive" .) (eq .Values.topology.mode "active-hot-standby") (and (hasKey .Values.topology "crossRegion") (ne (toString .Values.topology.crossRegion) "false")) -}}true{{- end -}}
{{- end -}}

{{/*
True ONLY when this install is an active-hot-standby REPLICA half — the
single condition under which the data instance renders a follower Cluster
instead of the primary/singleton Cluster + its Database/role/Secret
machinery. The primary-only templates (the Cluster, the Database CRs, the
Application CR) gate on isReplicaSide instead: a replica side renders none of
them before the pair is on either (SOV-649).
*/}}
{{- define "bp-postgres.renderReplicaHalf" -}}
{{- if and (include "bp-postgres.activeHotStandby" .) (eq (include "bp-postgres.side" .) "replica") -}}true{{- end -}}
{{- end -}}

{{/*
The #4460 PRE-FLIP SECONDARY window (#6796): side=replica/secondary while the
cnpg-pair flip (crossRegion / active-hot-standby) has NOT landed on this region.

This is the exact complement of renderReplicaHalf on the secondary side: the
region is already stamped `secondary` from cloud-init, but $ahs is still false,
and this region runs NO database Cluster yet: cluster.yaml renders none on a
replica side (SOV-649) and replica-cluster.yaml renders its Cluster at the flip.
What needs a Cluster (the binder, the base backup, the function test's login)
keys off this helper. A chart before SOV-649 ran a throwaway placeholder Cluster
`<instance>` here; the upgrade removes it, and while its Pods still end the mesh
stubs keep their extra selector term, which keys off this helper too.
*/}}
{{- define "bp-postgres.preFlipSecondary" -}}
{{- if and (eq (include "bp-postgres.side" .) "replica") (not (include "bp-postgres.activeHotStandby" .)) -}}true{{- end -}}
{{- end -}}

{{/*
bp-postgres.rolesRetired (SEC-292) — true once rolePasswords.retired is true:
every consumer of this instance logs in as a static role of the database
engine (databaseCredentials.static), so the owners are kept only to own the
objects. Then cluster.yaml declares each owner with login false and no
passwordSecret and names no bootstrap.initdb.secret, and role-secrets.yaml
renders no role Secret and no hub connection copy (with a peer region the
reader of the namespace stays). Kit slots 16a, 16c and 16d
set it from ConfigMap flux-system/bp-postgres-shared-retired, which the retire
gate (templates/retire-gate.yaml) writes only after the consumers run on their
static roles.
*/}}
{{- define "bp-postgres.rolesRetired" -}}
{{- if eq (toString (dig "retired" false (.Values.rolePasswords | default dict))) "true" -}}true{{- end -}}
{{- end -}}

{{/*
bp-postgres.staticRoles (SEC-292) — databaseCredentials.static, or none on a
pre-flip secondary (bp-postgres.preFlipSecondary): that region runs no Cluster
yet and its consumers log in to the primary region's (they read the copies the
primary region writes into this region's store), so
it gets no static role and no binder. As JSON {"static": [...]}.
The list also holds bp-postgres.functionTestRole when there is one.
*/}}
{{- define "bp-postgres.staticRoles" -}}
{{- $static := list -}}
{{- if not (include "bp-postgres.preFlipSecondary" .) -}}
{{- $static = (.Values.databaseCredentials | default dict).static | default list -}}
{{- end -}}
{{- with include "bp-postgres.functionTestRole" . }}{{ $static = append $static (fromJson .) }}{{ end -}}
{{- dict "static" $static | toJson -}}
{{- end -}}

{{/*
bp-postgres.functionTestRole (SEC-292) — the static entry of the function test
(templates/tests/function-test.yaml), as JSON, with
databaseCredentials.functionTest, a database and no pre-flip secondary: role
function_test of service account <release>-function-test of this namespace on
the first database, no setRole. It owns schema function_test there
(database.yaml), where the test writes, and holds no other privilege (CONNECT
is PUBLIC's). The same entry before and after the owners retire; it owns no
database, so the retire gate never counts its sessions.
*/}}
{{- define "bp-postgres.functionTestRole" -}}
{{- if and (.Values.databaseCredentials | default dict).functionTest (include "bp-postgres.legacyDatabases" . | fromJsonArray) (not (include "bp-postgres.preFlipSecondary" .)) -}}
{{- if ne (include "bp-postgres.namespace" .) .Release.Namespace }}{{ fail (printf "bp-postgres: databaseCredentials.functionTest needs the instance in the release's namespace %s, not %s: the test reads its role in the database's own namespace" .Release.Namespace (include "bp-postgres.namespace" .)) }}{{ end -}}
{{- dict "serviceAccount" (printf "%s-function-test" .Release.Name) "database" (index (include "bp-postgres.legacyDatabases" . | fromJsonArray) 0).name "role" "function_test" | toJson -}}
{{- end -}}
{{- end -}}

{{/*
DEMOTED (rejoin) shape — active? (#6149, chart 0.2.21)

TRUE when this install is the active-hot-standby PRIMARY half AND
`topology.demoted` is set — the region-A rejoin after a region-kill promote.
It is set through the DURABLE SOURCE SEAM (the automatic dr-failback actor that
once patched it is deleted, CTL-810): the bootstrap-kit Kustomization's
per-instance demotion substitute, kustomize
renders `topology.demoted: true` onto this instance's HelmRelease, and helm
re-renders the primary Cluster CR as a REPLICA CLUSTER of region-B. Never a live
`kubectl patch` of the Cluster CR — flux drift-correction reverts that mid-outage
(#5125-D1, hw256 G12).

Only consulted on the primary side: on side=replica the primary Cluster CR is not
rendered at all, so a stray `demoted: true` there is inert rather than confusing.
Flipping it back to false is the sovereign-admin's controlled switchback
(RUNBOOKS §6.1), after region-B has been demoted in turn.
*/}}
{{- define "bp-postgres.primaryDemoted" -}}
{{- $topology := .Values.topology | default dict -}}
{{- if and (not (include "bp-postgres.contractActive" .)) (include "bp-postgres.activeHotStandby" .) (eq (include "bp-postgres.side" .) "primary") (ne (toString (dig "demoted" false $topology)) "false") -}}true{{- end -}}
{{- end -}}

{{/*
Peer replication Service name (#6149) — the REVERSE-direction ClusterMesh alias.

`<instance>-mesh` carries region-A's primary read endpoint to region-B (the
forward WAL stream). `<instance>-replica-mesh` is its mirror: region-B's replica
Cluster publishes its `rw` (designated/promoted primary) endpoint under this
name, and region-A reaches it here. Declared on side=replica via the replica
Cluster CR's `spec.managed.services.additional[]` (selectorType rw, so it
follows the promotion), plus a zero-backend local stub on side=primary
(peer-mesh-service.yaml) because Cilium merges global services by name+namespace
— without the stub the name is NXDOMAIN on cluster-A.

Consumed by the dr-failback actor's peer probe AND by the demoted primary
Cluster's externalCluster (the region-A rejoin stream). Mirrors bp-cnpg-pair's
`cnpg-pair.peerReplicationServiceName` exactly.
*/}}
{{- define "bp-postgres.peerReplicationServiceName" -}}
{{- printf "%s-replica-mesh" (include "bp-postgres.instanceName" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Whether this install publishes the ClusterMesh-global `-mesh` (read) +
`-mesh-rw` (write) Service aliases — gated on `topology.clusterMesh.enabled`
+ a MULTI-REGION signal, deliberately DECOUPLED from `activeHotStandby` (#4460).

WHY decoupled (the #4460 root cause): the secondary region's consumer host
(keycloak/gitea/harbor `externalDatabase.host`) is baked to
`<instance>-mesh-rw.shared-data…` UNCONDITIONALLY at cloud-init boot whenever
`enable_shared_pg=true` (cloudinit-control-plane.tftpl), AND #4439's
patchSecondaryCrossRegionPGHosts re-stamps the same. But the `-mesh-rw` global
Service used to render ONLY under `$ahs` (`crossRegion=true`), which flips true
LATE — after full ClusterMesh convergence AND the cnpg-pair replication flip
(`SOVEREIGN_ENABLE_CNPG_PAIR=true`, catalyst-api enableCNPGPairAfterFullMesh).
So during the entire pre-flip window — and PERMANENTLY if the mesh never
converges (`0 remote clusters ready`) — the baked host had no backing Service
→ NXDOMAIN → region-B CrashLoop (the §2/§6 UAT walkers' symptom; also gates the
#4275 region-kill walk).

Host RESOLUTION is a mesh property; WAL REPLICATION is a cnpg-pair property.
Publishing these `service.cilium.io/global` aliases the moment ClusterMesh is
enabled (not when replication flips) lets the secondary's host resolve
cross-mesh to the primary's `-rw`/`-r` endpoint as soon as the mesh peers.

MULTI-REGION SIGNAL (not just clusterMesh.enabled): a TRUE singleton
(single-region prov) must stay byte-identical — NO mesh aliases, NO
`service.cilium.io/global` annotation. The signal that distinguishes a pre-flip
SECONDARY-of-a-2-region-prov from a true singleton is that BOTH
`topology.primary.region` AND `topology.replica.region` are non-empty:
cloud-init stamps SOVEREIGN_PRIMARY_REGION + SOVEREIGN_REPLICA_REGION onto EVERY
region's bootstrap-kit substitute at boot (cloudinit-control-plane.tftpl,
unconditional), so both are populated on a 2-region prov from the very first
reconcile — BEFORE and independent of the cnpg-pair flip. A single-region prov
leaves replica.region empty, so the aliases never render there. This is the
exact same precondition the cnpg-pair flip itself `required`s (distinct
non-empty primary/replica regions), so the two gates can never disagree.

nil-safe: clusterMesh / primary / replica may be absent on a direct chart
consumer that --sets only `mode`. The values.yaml defaults them, but dig keeps
the helper panic-free even when an overlay nulls the sub-map. Sprig-safe
`ne (toString …) "false"` so a literal clusterMesh.enabled=false (operator
opt-out) is honoured.
*/}}
{{- define "bp-postgres.meshGlobalServices" -}}
{{- $topology := .Values.topology | default dict -}}
{{- $cmOn := ne (toString (dig "clusterMesh" "enabled" true $topology)) "false" -}}
{{- $primaryRegion := dig "primary" "region" "" $topology -}}
{{- $replicaRegion := dig "replica" "region" "" $topology -}}
{{- $multiRegion := and (ne (trim (toString $primaryRegion)) "") (ne (trim (toString $replicaRegion)) "") -}}
{{- if and $cmOn $multiRegion -}}true{{- end -}}
{{- end -}}

{{/*
Region resolution — FAIL CLOSED (#5639).

WHY THIS EXISTS. In active-hot-standby BOTH Cluster halves pin themselves to a
region with a REQUIRED nodeAffinity on the `openova.io/region` node label
(cluster.yaml primary, replica-cluster.yaml follower). Until 0.2.17 both sites
read `.Values.topology.<side>.region` directly, so an install that never set the
key rendered

    values: [""]                 <- matchExpressions In [empty string]
    openova.io/region: ""        <- the CR label

which no node can ever satisfy. That is not a slow schedule; it is unschedulable
FOREVER, and every status surface above it reports success: Helm rendered valid
YAML, the apiserver accepted the Cluster, the HelmRelease went
`install succeeded`, and the Application card showed a green badge over a
database that never had a running primary.

Proven live on hw292 (2026-08-03, #5639): the per-Org Cluster
`hw292-omani-works/postgres` sat at phase="Setting up primary" for 7+ hours with

    nodeAffinity required: openova.io/region In [""]
    node label, all 4 nodes:  openova.io/region=hw-me-east-215-a-rtz-prod
    FailedScheduling: 0/4 nodes are available: 4 node(s) didn't match Pod's
                      node affinity/selector

against the CONTROL of a healthy cnpg/cnpg-pair primary on the same cluster
carrying `openova.io/region=[hw-me-east-215-a-rtz-prod]`. The per-Org
HelmRelease values were `{"topology":{"mode":"active-hot-standby"}}` — mode set,
region absent.

WHAT THESE HELPERS DO. They make an unresolvable region an INSTALL ERROR naming
the exact missing key, instead of an empty selector. `required` is Helm's
fail-closed primitive and it treats the empty string as missing, which is
precisely the shape values.yaml ships (`topology.primary.region: ""`). This is
the SAME guard bp-wordpress-tenant has had since its own D31 work
(`bp-wordpress-tenant.validateActiveHotStandbyRegions`, _helpers.tpl) — the
sibling chart already refused to render a half-declared pair; bp-postgres was
the one that drifted.

SCOPE. Only the active-hot-standby render consumes a region, so these helpers
are included ONLY from inside the `$ahs` branch of cluster.yaml and from
replica-cluster.yaml (which is itself gated on renderReplicaHalf = ahs AND
side=replica). A SINGLETON install has no nodeAffinity and needs no region — its
render is byte-identical to 0.2.16, and the bootstrap-kit slots (16a/16c/16d)
are unaffected because cloud-init stamps SOVEREIGN_PRIMARY_REGION /
SOVEREIGN_REPLICA_REGION into every region's substitutes unconditionally
(cloudinit-control-plane.tftpl; primary_region_canonical_label is non-empty on
both the Hetzner and Huawei providers).

nil-safe via `dig`, same as meshGlobalServices above: an overlay that nulls the
`topology` map or its `primary`/`replica` sub-maps reaches `required` with ""
rather than panicking on a nil dereference.
*/}}
{{- define "bp-postgres.primaryRegion" -}}
{{- $topology := .Values.topology | default dict -}}
{{- required "bp-postgres: topology.primary.region is REQUIRED in active-hot-standby mode (topology.mode=active-hot-standby or topology.crossRegion=true). It is the canonical openova.io/region NODE LABEL the primary Cluster's required nodeAffinity pins on — set it from this Sovereign's SOVEREIGN_PRIMARY_REGION (e.g. hz-fsn-rtz-prod). Rendering it empty emits 'openova.io/region In [\"\"]', which no node can ever satisfy, so the primary is unschedulable forever while the HelmRelease still reports install succeeded (#5639)." (dig "primary" "region" "" $topology) -}}
{{- end -}}

{{/*
Replica half of bp-postgres.primaryRegion — same fail-closed contract for the
follower Cluster's region pin. replica-cluster.yaml renders ONLY when
renderReplicaHalf is true (active-hot-standby AND side=replica), so every call
site here is already inside the cross-region shape; an empty replica.region at
that point is the identical #5639 defect on cluster-B.
*/}}
{{- define "bp-postgres.replicaRegion" -}}
{{- $topology := .Values.topology | default dict -}}
{{- required "bp-postgres: topology.replica.region is REQUIRED when rendering the active-hot-standby REPLICA half (topology.side=replica|secondary). It is the canonical openova.io/region NODE LABEL the follower Cluster's required nodeAffinity pins on — set it from this Sovereign's SOVEREIGN_REPLICA_REGION (e.g. hz-hel-rtz-prod). Rendering it empty emits 'openova.io/region In [\"\"]', which no node can ever satisfy, so the follower is unschedulable forever while the HelmRelease still reports install succeeded (#5639)." (dig "replica" "region" "" $topology) -}}
{{- end -}}

{{/*
The follower Cluster CR name on the replica side. Distinct from the
primary instance name (which the consumer host `<instance>-rw` resolves
to) so the two Cluster CRs never collide and bp-continuum's switchover
sequencer can find each side. Mirrors bp-cnpg-pair's `<fullname>-replica`.
*/}}
{{- define "bp-postgres.replicaName" -}}
{{- printf "%s-replica" (include "bp-postgres.instanceName" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
ClusterMesh-global replication Service alias the replica's externalCluster
dials to reach the primary's read endpoint over Cilium ClusterMesh.

Named `<instance>-mesh` (NOT `<instance>-r`, which would collide with the
CNPG-auto-created `-r` Service — the bp-cnpg-pair 0.1.0 "refusing to
reconcile service" incident). On the primary side it is declared via the
primary Cluster CR's `spec.managed.services.additional[]` (CNPG owns it,
annotated `service.cilium.io/global: "true"`); on the replica side a
same-named stub Service (zero local backends) lets Cilium merge the two
into one global service so the host resolves and traffic crosses the mesh.
*/}}
{{- define "bp-postgres.replicationServiceName" -}}
{{- printf "%s-mesh" (include "bp-postgres.instanceName" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
ClusterMesh-global WRITE Service alias the cross-region CONSUMER apps
(grafana/keycloak/powerdns-admin) dial so their DB host resolves identically
in BOTH regions and always routes to the CURRENT primary's write endpoint.

The design's repeated promise — "the consumer host `<instance>-rw` is
unchanged across regions" (16a/16c headers, cluster.yaml) — was never met:
CNPG's auto-created `<instance>-rw` Service is region-LOCAL (it exists only
where the named primary Cluster runs), and the existing `<instance>-mesh`
global Service is `selectorType: r` (READ-only), so a consumer in the replica
region that points at `<instance>-rw` gets NXDOMAIN (#3629: grafana/keycloak/
powerdns-admin crashlooped on `shared-pg-*-rw.shared-data` in region-B).

Named `<instance>-mesh-rw` (NOT `<instance>-rw`, which collides with CNPG's
auto-created `-rw` Service — the bp-cnpg-pair "refusing to reconcile service,
not owned by the cluster" incident). On the primary side it is declared via
the primary Cluster CR's `spec.managed.services.additional[]` with
`selectorType: rw` (CNPG ≥1.22), annotated `service.cilium.io/global: "true"`;
on the replica side a same-named stub (zero local backends) lets Cilium merge
the two into one global service so the host resolves and WRITES cross the mesh
to the primary's primary instance. Promotion (bp-continuum flips the CR sides)
re-homes the `rw` selector to whichever region is primary, so the consumer
host needs no change on failover.
*/}}
{{- define "bp-postgres.writeServiceName" -}}
{{- printf "%s-mesh-rw" (include "bp-postgres.instanceName" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
ClusterMesh-global ALL-INSTANCES liveness alias `<instance>-mesh-any` (#6874 D2).

`<instance>-mesh` selects `cnpg.io/instanceRole: primary` ONLY (selectorType rw,
#5473 — the replication source MUST be the primary's walsender). That is the
right selector for the WAL stream and the WRONG one for a liveness probe: the
alias goes dark whenever the named cluster has NO ELECTED PRIMARY, which is
exactly the window of a CNPG local failover inside a healthy region. Measured
on hw307 (2026-09-07 06:02-06:05Z): region A lost ONE instance of a 3-instance
cluster with all five nodes Ready; CNPG's own failover started 98s later and
spent another ~30s on "Wrong target primary"; the region-B promoter's 120s
primaryDownHoldSeconds expired first and cross-region-promoted, dragging the
pair through demote / re-clone / switchback for a single-Pod outage.

This alias selects `cnpg.io/cluster: <instance>` with NO role term, so it has
backends as long as ANY instance of the named cluster answers. The dr-promoter
probes BOTH aliases and classifies:
  primary-dark + any-alive  => region A ALIVE but PRIMARY-LESS (local failover
                               in progress) — the SLOW primaryMissingHoldSeconds
                               clock, so a region whose standbys answer but never
                               elect a primary still fails over eventually;
  primary-dark + any-dark   => region A UNREACHABLE — the existing FAST
                               primaryDownHoldSeconds clock.
Rendered as a standalone Service on EVERY side and shape (any-mesh-service.yaml):
the name is not CNPG-reserved and the selector never has to follow the primary,
so it needs no managed.services entry and resolves in every shape (steady /
pre-flip / promoted / demoted) by construction.
*/}}
{{- define "bp-postgres.anyServiceName" -}}
{{- printf "%s-mesh-any" (include "bp-postgres.instanceName" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Is the pair CURRENTLY failed over to region-B? (#6753)

The #6149 AUTOMATIC DR path does NOT switch the pair in place — it PROMOTES the
SEPARATE `<instance>-replica` Cluster (region B, topology.promoted=true) and
DEMOTES the named `<instance>` Cluster (region A, topology.demoted=true). So the
writable primary moves to a Cluster with a DIFFERENT `cnpg.io/cluster` label,
and any alias hard-bound to `cnpg.io/cluster: <instance>` stops resolving to it.

TRUE when the local half reports the failed-over role for its side:
  - side=primary  : topology.demoted  (bp-postgres.primaryDemoted — already
                    side-scoped: it is false unless side=primary AND demoted)
  - side=replica  : topology.promoted (only meaningful on the replica half; the
                    primary half never carries `promoted`)
The two flags are driven together by the DR actors (region A demoted ⇔ region B
promoted), so this helper — evaluated independently on each cluster — returns the
SAME answer on both. Default (neither set) → false → steady state, and every
alias selector below is byte-identical to pre-0.2.25.
*/}}
{{- define "bp-postgres.pairFailedOver" -}}
{{- if (include "bp-postgres.contractActive" .) -}}
{{- /* Under the contract: the writer is the replica-home member. */ -}}
{{- if eq (include "openova.topology.get" . | fromJson).primary (include "bp-postgres.replicaRegion" .) -}}true{{- end -}}
{{- else -}}
{{- $topology := .Values.topology | default dict -}}
{{- $demotedPrimary := eq (include "bp-postgres.primaryDemoted" .) "true" -}}
{{- $promotedReplica := and (ne (include "bp-postgres.side" .) "primary") (ne (toString (dig "promoted" false $topology)) "false") -}}
{{- if or $demotedPrimary $promotedReplica -}}true{{- end -}}
{{- end -}}
{{- end -}}

{{/*
The CNPG Cluster whose primary CURRENTLY holds the writable endpoint the
consumer `-mesh`/`-mesh-rw` aliases must select (#6753).

Steady state → the named `<instance>` primary (region A). After a #6149 promote →
the promoted `<instance>-replica` (region B). Selecting THIS cluster on both
sides is what makes the ClusterMesh-global `-mesh-rw` follow the promotion: the
promoted region contributes REAL local backends (its `<instance>-replica` primary
Pod), and the demoted region contributes a zero-backend same-named stub so the
name still resolves and traffic crosses the mesh to the writable region.

Mirrors the reverse `-replica-mesh` alias, which already tracks promotion via
CNPG's `selectorType: rw` on the replica Cluster (peerReplicationServiceName).
*/}}
{{- define "bp-postgres.consumerAliasCluster" -}}
{{- if eq (include "bp-postgres.pairFailedOver" .) "true" -}}
{{- include "bp-postgres.replicaName" . -}}
{{- else -}}
{{- include "bp-postgres.instanceName" . -}}
{{- end -}}
{{- end -}}

{{/*
Sanitise an arbitrary string into an RFC 1123 DNS-subdomain-safe name
fragment so it can be used in a k8s resource name. PostgreSQL identifiers
(role/database names) legally contain underscores (e.g. `openova_flow`),
but k8s object names may NOT — a Secret named `shared-pg-c-openova_flow`
is rejected with `metadata.name: Invalid value … must be lowercase RFC
1123`. This lowercases and replaces every run of non-[a-z0-9-] with a
single `-`, then trims leading/trailing `-`. (#3375 hw133 — bp-postgres-
shared-c was Stalled on exactly this, which blocked the whole
bp-catalyst-platform dependsOn chain.)
*/}}
{{- define "bp-postgres.k8sName" -}}
{{- regexReplaceAll "[^a-z0-9-]+" (lower (toString .)) "-" | trimAll "-" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
The Secret name CNPG reconciles a managed role's password FROM. When a
binding omits `passwordSecret`, default to `<instance>-<owner>` so a
CNPG-bootstrapped role Secret (or a same-named consumer Secret) lines up.
The owner segment is sanitised (k8sName) so an owner like `openova_flow`
yields the valid `…-openova-flow` instead of an underscore'd invalid name.
*/}}
{{- define "bp-postgres.roleSecretName" -}}
{{- $instance := include "bp-postgres.instanceName" .ctx -}}
{{- if .db.passwordSecret -}}
{{- .db.passwordSecret -}}
{{- else -}}
{{- printf "%s-%s" $instance (include "bp-postgres.k8sName" .db.owner) -}}
{{- end -}}
{{- end -}}

{{/*
bp-postgres.secretRegions (SEC-231) — the regions of the role passwords of
templates/role-secrets.yaml, as JSON {self, peers, primary}; the form of
bp-keycloak.secretRegions. The regions hold one database (the pair streams
its catalog), so each role password is ONE value in every region: the
primary side births it and pushes it into each peer's store. Inputs, from
kit slots 16a, 16c and 16d (.Values.secretRegions): selfRegion
(SOVEREIGN_REGION_CANONICAL_LABEL) and regions (SOVEREIGN_REGIONS_JSON, a
JSON array of region ids or of objects with cloudRegion, the form
bp-external-secrets-stores reads to name ClusterSecretStore vault-<peer>).
The peers are the region ids other than self. No silent empty: the render
fails, naming both values, when regions holds two or more ids and self is
none of them (a region label against ids that are the cloud's own region
names, until those ids are the labels, ADR-0015 D3), and when regions is
not empty and self is empty. Such a release would render no
peer, a replica side then nothing, and the catalyst API's cross-region copy
skips ExternalSecret-owned Secrets since CLD-168, so nothing else brings
the values there. One region id (self that id or another label: one region
has no peer) and an empty regions keep the one-region shape, no peer.
primary is the side this release renders (bp-postgres.side), the role the
rest of the chart already follows.
*/}}
{{- define "bp-postgres.secretRegions" -}}
{{- $sr := .Values.secretRegions | default dict -}}
{{- $self := $sr.selfRegion | default "" | toString | trim -}}
{{- $raw := $sr.regions | default "" -}}
{{- $items := list -}}
{{- if kindIs "string" $raw -}}
{{- if ne (trim $raw) "" -}}{{- $items = fromJsonArray $raw -}}{{- end -}}
{{- else if kindIs "slice" $raw -}}
{{- $items = $raw -}}
{{- end -}}
{{- $ids := list -}}
{{- range $items -}}
{{- $id := "" -}}
{{- if kindIs "map" . -}}{{- $id = .cloudRegion | default "" | toString | trim -}}{{- else -}}{{- $id = . | toString | trim -}}{{- end -}}
{{- if and (ne $id "") (not (has $id $ids)) -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $id) -}}
{{- fail (printf "bp-postgres: secretRegions.regions: region id %q is not a DNS label" $id) -}}
{{- end -}}
{{- $ids = append $ids $id -}}
{{- end -}}
{{- end -}}
{{- if and (ne (len $ids) 0) (eq $self "") -}}
{{- fail (printf "bp-postgres: secretRegions.selfRegion %q is empty while secretRegions.regions holds the region ids %s: the own id of this region must be one of them (SEC-231)" $self (join ", " $ids)) -}}
{{- end -}}
{{- if and (ge (len $ids) 2) (not (has $self $ids)) -}}
{{- fail (printf "bp-postgres: secretRegions.selfRegion %q is none of the region ids %s of secretRegions.regions: no peer region would receive a role password (SEC-231)" $self (join ", " $ids)) -}}
{{- end -}}
{{- $peers := list -}}
{{- if and (ne $self "") (has $self $ids) -}}
{{- range $ids -}}{{- if ne . $self -}}{{- $peers = append $peers . -}}{{- end -}}{{- end -}}
{{- end -}}
{{- dict "self" $self "peers" $peers "primary" (not (include "bp-postgres.isReplicaSide" .)) | toJson -}}
{{- end -}}

{{/*
The PRIMARY half's application-owner Secret name — the ONE credential object
the bootstrap owner is keyed from in every shape (hw307 2026-09-13, the
replica-side twin of #5504):
  - with bindings: the first binding's role Secret (bp-postgres.roleSecretName),
    which cluster.yaml names in bootstrap.initdb.secret AND managed.roles[]
    .passwordSecret on the primary;
  - with no bindings: CNPG's own default `<instance>-app` (the Secret initdb
    mints for the neutral `app` owner on the primary).
replica-cluster.yaml (the region-B follower) and the #6149 demoted rejoin shape
in cluster.yaml name it in bootstrap.pg_basebackup.secret so that a promotion
can never mint a second, random credential for the same role.
*/}}
{{- define "bp-postgres.primaryAppSecretName" -}}
{{- $first := first (include "bp-postgres.legacyDatabases" . | fromJsonArray) -}}
{{- if $first -}}
{{- include "bp-postgres.roleSecretName" (dict "ctx" . "db" $first) -}}
{{- else -}}
{{- printf "%s-app" (include "bp-postgres.instanceName" .) -}}
{{- end -}}
{{- end -}}

{{/* Common labels applied to every resource the chart emits. */}}
{{- define "bp-postgres.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: bp-postgres
app.kubernetes.io/instance: {{ .Release.Name }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
catalyst.openova.io/blueprint: bp-postgres
catalyst.openova.io/data-instance: {{ include "bp-postgres.instanceName" . | quote }}
{{- end -}}

{{- /*
═══════════════════════════════════════════════════════════════════════════
ADR-0015 D2/D8 — the openova.topology contract (chart 0.2.33)
═══════════════════════════════════════════════════════════════════════════
The data instance consumes the ONE contract (platform/topology-lib):

  openova.topology: {mode, self, primary, peers}      region ids
  database.topology.promotionToken                    CNPG demotion token
  database.topology.peerStandby                       true = a write also waits
                                                      for the other region

For the bootstrap-kit shared instances (slots 16a/16c/16d) it is delivered per
region from Git: the application-controller writes
clusters/<fqdn>/regions/<r>/platform/<instance>.yaml in the Sovereign region
repo (a carrier ConfigMap) and the slot HelmRelease merges it via `valuesFrom`;
Continuum moves `primary` + `promotionToken` region by region, waiting on CNPG's
own demotionToken / lastPromotionToken.

ACTIVE when the contract is multi-region AND both member pins are set —
topology.primary.region (keeps the `<instance>` Cluster, the consumer host
`<instance>-rw`) and topology.replica.region (keeps `<instance>-replica`). The
pins are the clusterNames-pin mechanism: the existing per-region names never
change, so adopting the live hw307 pair renames nothing. Without the pins the
chart renders exactly as 0.2.32.

MAPPING onto the existing shapes — no second vocabulary:

  contract                         bp-postgres
  ──────────────────────────────   ─────────────────────────────────────────
  self == topology.primary.region  side=primary  (cluster.yaml, `<instance>`)
  self == topology.replica.region  side=replica  (replica-cluster.yaml)
  primary (region id)              spec.replica.primary = that region's member
                                   (CNPG ≥1.24 distributed topology); the
                                   consumer aliases `-mesh` / `-mesh-rw` follow
                                   it (pairFailedOver ⇔ primary is the replica
                                   home), so DNS/traffic move with the render
  database.topology.promotionToken spec.replica.promotionToken on the member
                                   being promoted
  database.topology.peerStandby    true = the writer waits for the other region's
                                   member too (see bp-postgres.synchronous);
                                   absent = for a standby of its own region

UNDER THE CONTRACT the imperative seams stay OFF: the topology.demoted /
topology.promoted reshapes and the chart's own Continuum CR (the region file
carries it). The dr-promoter / dr-failback actors are deleted (CTL-810).
*/ -}}

{{- define "bp-postgres.contractActive" -}}
{{- $topology := .Values.topology | default dict -}}
{{- if and (include "openova.topology.get" . | fromJson).multiRegion (ne (toString (dig "primary" "region" "" $topology)) "") (ne (toString (dig "replica" "region" "" $topology)) "") -}}true{{- end -}}
{{- end -}}

{{- /* The member (Cluster CR name) pinned to a region id. */ -}}
{{- define "bp-postgres.memberName" -}}
{{- if eq .region (include "bp-postgres.primaryRegion" .ctx) -}}
{{- include "bp-postgres.instanceName" .ctx -}}
{{- else if eq .region (include "bp-postgres.replicaRegion" .ctx) -}}
{{- include "bp-postgres.replicaName" .ctx -}}
{{- else -}}
{{- fail (printf "openova.topology region %q is neither topology.primary.region (%q) nor topology.replica.region (%q) — the data instance's members are pinned to those two regions" .region (include "bp-postgres.primaryRegion" .ctx) (include "bp-postgres.replicaRegion" .ctx)) -}}
{{- end -}}
{{- end -}}

{{- define "bp-postgres.contractSide" -}}
{{- $t := include "openova.topology.get" . | fromJson -}}
{{- include "openova.topology.assertMode" (dict "ctx" . "supported" (list "active-hot-standby" "active-passive")) -}}
{{- if eq (include "bp-postgres.primaryRegion" .) (include "bp-postgres.replicaRegion" .) -}}
{{- fail "bp-postgres: topology.primary.region and topology.replica.region must differ" -}}
{{- end -}}
{{- range (concat (list $t.self $t.primary) $t.peers) -}}
{{- $_ := include "bp-postgres.memberName" (dict "ctx" $ "region" .) -}}
{{- end -}}
{{- if eq $t.self (include "bp-postgres.primaryRegion" .) -}}primary{{- else -}}replica{{- end -}}
{{- end -}}

{{- /* "true" when THIS release renders the writer (contract mode only). */ -}}
{{- define "bp-postgres.contractIsPrimary" -}}
{{- if (include "openova.topology.get" . | fromJson).isPrimary -}}true{{- end -}}
{{- end -}}

{{- /* The distributed-topology `replica:` body for THIS member (contract mode). */ -}}
{{- define "bp-postgres.contractReplica" -}}
{{- $t := include "openova.topology.get" . | fromJson -}}
{{- $self := include "bp-postgres.memberName" (dict "ctx" . "region" $t.self) -}}
{{- $peer := include "bp-postgres.memberName" (dict "ctx" . "region" (first $t.peers)) -}}
self: {{ $self }}
primary: {{ include "bp-postgres.memberName" (dict "ctx" . "region" $t.primary) }}
source: {{ $peer }}
{{- $tok := dig "database" "topology" "promotionToken" "" (.Values | toJson | fromJson) }}
{{- if and $t.isPrimary $tok }}
promotionToken: {{ $tok | quote }}
{{- end }}
{{- end -}}

{{- /* "true" when this release can hold a write for the other region's member
     (bp-postgres.synchronous): the contract is on, replication is synchronous,
     one standby is asked for (the other region has one member), and the region
     has one instance or at least three. With two, one restart of the only local
     standby would stop every write, so two instances keep the ordinary fence.
     The Cluster carries the answer as the annotation
     openova.io/peer-standby-rule: Continuum applies its rule only there, so it
     leaves every other database, and one of an older chart, as it is. */ -}}
{{- define "bp-postgres.peerRule" -}}
{{- $r := .Values.topology.replication -}}
{{- $ha := int (default 3 .Values.topology.haInstances) -}}
{{- if and (eq (include "bp-postgres.contractActive" .) "true") (eq (default "sync" $r.mode) "sync") (eq (int (default 1 $r.sync.numSync)) 1) (ne $ha 2) -}}true{{- end -}}
{{- end -}}

{{- /* "true" when a write waits for the other region's member. Only a Continuum
     that can also take it back writes database.topology.peerStandby, after that
     member has caught up. Until then the render is the one from before the rule:
     this chart under an older Continuum changes nothing. */ -}}
{{- define "bp-postgres.peerStandby" -}}
{{- if and (dig "database" "topology" "peerStandby" false (.Values | toJson | fromJson)) (eq (include "bp-postgres.peerRule" .) "true") -}}true{{- end -}}
{{- end -}}

{{- /* "true" when THIS release's writer replicates synchronously: the mode is
     sync, and a standby exists. Under the contract a region of one instance has
     none but the other region's member; without that one there is no fence, and
     CNPG's webhook refuses a fence without a standby. */ -}}
{{- define "bp-postgres.syncOn" -}}
{{- $noStandby := and (eq (include "bp-postgres.peerRule" .) "true") (ne (include "bp-postgres.peerStandby" .) "true") (eq (int (default 3 .Values.topology.haInstances)) 1) -}}
{{- if and (eq (default "sync" .Values.topology.replication.mode) "sync") (not $noStandby) -}}true{{- end -}}
{{- end -}}

{{- /* The writer's `spec.postgresql.synchronous` body (CNPG-native; the raw
     parameter `synchronous_standby_names` is refused by CNPG's webhook).

     CNPG fills the standby list with the instances of its OWN Cluster and never
     with the other region's member, which is a Cluster of its own. A commit is
     then confirmed by a standby in the region that can be lost, and the other
     region follows asynchronously.

     WITH bp-postgres.peerStandby a commit returns when TWO standbys have it on
     disk: the other region's member (a streaming member's application_name is
     its Cluster name) and one instance of this region:
     `FIRST 2 (<other member>, <local>)`. Losing the other region, or the
     primary's node here, then loses no confirmed write: the consistency side of
     CAP and of PACELC.
       - The list has exactly these two names. A third would let two local
         instances confirm a write that the other region does not have.
       - maxStandbyNamesFromCluster 1 leaves the choice of the local name to
         CNPG, which takes a READY standby first: when the named one falls away,
         CNPG names another instance and reloads, and the waiting commits go on.
         That takes a second local standby and a running database operator.
       - failoverQuorum lets CNPG promote inside this region only when the
         instance named here is there to be promoted. While it is not, CNPG
         waits for it, and never promotes one that may lack a confirmed write.
     A region of one instance has no local standby: there the other region's
     member is the only name, and the failover goes to it.

     While the other region does not answer, writes wait. When it is LOST, or
     its member no longer follows, for longer than regionLossSeconds, Continuum
     takes database.topology.peerStandby out of this region's file: its name
     goes, and CNPG lists the instances of this region again. Continuum never
     sets it where it could not take it back. */ -}}
{{- define "bp-postgres.synchronous" -}}
{{- $pinned := eq (include "bp-postgres.peerStandby" .) "true" -}}
{{- $local := and $pinned (gt (int (default 3 .Values.topology.haInstances)) 1) -}}
method: first
number: {{ ternary 2 (int (default 1 .Values.topology.replication.sync.numSync)) $local }}
dataDurability: required
{{- if $pinned }}
{{- $t := include "openova.topology.get" . | fromJson }}
{{- if $local }}
failoverQuorum: true
{{- end }}
maxStandbyNamesFromCluster: {{ ternary 1 0 $local }}
standbyNamesPre:
  - {{ include "bp-postgres.memberName" (dict "ctx" . "region" (first $t.peers)) | quote }}
{{- end }}
{{- end -}}

{{- /* The writer's `synchronous_commit`. While a write waits for the other
     region's member it is `on`: until each named standby has the write on its
     DISK. That is all the fence promises, because a promoted member first
     replays everything it has received. `remote_apply` would also wait for the
     replay, so a standby that receives but does not replay (a paused or
     conflicting replay) would stop every write without protecting any; Continuum
     reports such a member and does not begin a move to it. No consumer reads
     from a standby. */ -}}
{{- define "bp-postgres.syncCommit" -}}
{{- if eq (include "bp-postgres.peerStandby" .) "true" -}}on
{{- else -}}{{ default "remote_apply" .Values.topology.replication.sync.commit }}
{{- end -}}
{{- end -}}

{{- /* Both members as externalClusters (CNPG's distributed topology lists
     every member). `<instance>` is reached over `-mesh`, `<instance>-replica`
     over `-replica-mesh`; each presents THIS member's streaming_replica client
     cert. The `<instance>` entry keeps its root pin (the replica half's proven
     forward stream); the `-replica` entry carries none (its server chain is
     signed by the replica's own CA — the hw278 lesson). */ -}}
{{- define "bp-postgres.contractExternalClusters" -}}
{{- $first := first (include "bp-postgres.legacyDatabases" . | fromJsonArray) -}}
{{- $db := (default (dict) $first).name | default "app" -}}
{{- $inst := include "bp-postgres.instanceName" . -}}
- name: {{ $inst }}
  connectionParameters:
    host: {{ include "bp-postgres.replicationServiceName" . }}
    port: "5432"
    user: streaming_replica
    sslmode: require
    dbname: {{ $db | quote }}
  sslKey:
    name: {{ $inst }}-replication
    key: tls.key
  sslCert:
    name: {{ $inst }}-replication
    key: tls.crt
  sslRootCert:
    name: {{ $inst }}-ca
    key: ca.crt
- name: {{ include "bp-postgres.replicaName" . }}
  connectionParameters:
    host: {{ include "bp-postgres.peerReplicationServiceName" . }}
    port: "5432"
    user: streaming_replica
    sslmode: require
    dbname: {{ $db | quote }}
  sslKey:
    name: {{ $inst }}-replication
    key: tls.key
  sslCert:
    name: {{ $inst }}-replication
    key: tls.crt
{{- end -}}

{{- /* openova.io/topology-primary — what Helm APPLIED, read by Continuum (the
     slot HelmRelease's spec.values do not carry the contract). */ -}}
{{- define "bp-postgres.topologyAnnotations" -}}
{{- if (include "bp-postgres.contractActive" .) }}
openova.io/topology-primary: {{ (include "openova.topology.get" . | fromJson).primary | quote }}
{{- if eq (include "bp-postgres.peerRule" .) "true" }}
openova.io/peer-standby-rule: "true"
{{- end }}
{{- end }}
{{- end -}}

{{- /*
Scheduled backup of the database cluster (decision record 0036, B1 database
row, B3 and B7; FND-183). An installation that names the Sovereign's bucket
(backup.objectStore.bucket) gets the backup; it must then also give the
bucket's endpoint, the canonical region label of the path (backup.region) and
the Secret in the Cluster's namespace that holds the bucket's key pair
(backup.objectStore.secretName, keys s3-access-key, s3-secret-key and
s3-region, the keys of the Sovereign's object-storage Secret), or the render
fails. The chart renders no Secret: the operator takes a static object-store
key only as a Secret reference, and that Secret is the register entry
database-backup-bucket. The write-ahead log is archived continuously to
s3://<bucket>/database/<region>/<namespace>/<archive>/ (bp-postgres.cnpgArchiveName:
one archive per life of the database), and a ScheduledBackup
(templates/backup.yaml) takes a base backup on backup.schedule, kept for
backup.retentionPolicy.
*/ -}}
{{- define "bp-postgres.backupOn" -}}
{{- if ne (toString (dig "objectStore" "bucket" "" (.Values.backup | default dict))) "" -}}true{{- end -}}
{{- end -}}

{{- /* The Cluster this release renders: the replica half or the primary. */ -}}
{{- define "bp-postgres.backupCluster" -}}
{{- if include "bp-postgres.renderReplicaHalf" . -}}
{{- include "bp-postgres.replicaName" . -}}
{{- else -}}
{{- include "bp-postgres.instanceName" . -}}
{{- end -}}
{{- end -}}

{{- /* One required value of the backup: key is a path below backup. */ -}}
{{- define "bp-postgres.backupValue" -}}
{{- $b := .ctx.Values.backup | default dict -}}
{{- $v := "" -}}
{{- if eq .key "region" -}}
{{- $v = $b.region -}}
{{- else -}}
{{- $v = get (dig "objectStore" dict $b) (trimPrefix "objectStore." .key) -}}
{{- end -}}
{{- required (printf "bp-postgres: backup.%s is required when backup.objectStore.bucket is set (decision record 0036, B1 database row)" .key) $v -}}
{{- end -}}

{{- /* The path every archive of this namespace lies under. */ -}}
{{- define "bp-postgres.backupPath" -}}
{{- printf "s3://%s/database/%s/%s" (include "bp-postgres.backupValue" (dict "ctx" . "key" "objectStore.bucket")) (include "bp-postgres.backupValue" (dict "ctx" . "key" "region")) (include "bp-postgres.namespace" .) -}}
{{- end -}}

{{- /*
The name of the archive, one per life of the database (one data directory). The
operator refuses a non-empty archive for a new data directory, so a Cluster made
again under its old name must not come back to its old archive: it would never
archive, and PostgreSQL keeps every segment until the volume is full.
  - The Cluster stands with an archive: that archive, whatever its name is. A
    running database never changes it. (No serverName means the Cluster's name.)
  - It does not stand, or stands without one: <cluster>-<UTC time of the render>.
lookup is empty only when the object is not found; a refused or failed read
fails the render, and the running objects stay as they are. The name is taken
once per render and kept in the values block, so that every object carries it.
*/ -}}
{{- define "bp-postgres.cnpgArchiveName" -}}
{{- $names := .Values.backup.archiveNames | default dict -}}
{{- $namespace := include "bp-postgres.namespace" . -}}
{{- $name := include "bp-postgres.backupCluster" . -}}
{{- $key := printf "%s/%s" $namespace $name -}}
{{- if not (hasKey $names $key) -}}
{{- $live := lookup "postgresql.cnpg.io/v1" "Cluster" $namespace $name | default dict -}}
{{- $store := dig "spec" "backup" "barmanObjectStore" (dict) $live -}}
{{- $archive := printf "%s-%s" $name (dateInZone "20060102t150405z" now "UTC") -}}
{{- if $store -}}{{- $archive = $store.serverName | default $name -}}{{- end -}}
{{- $_ := set $names $key $archive -}}
{{- $_ := set .Values.backup "archiveNames" $names -}}
{{- end -}}
{{- get $names $key -}}
{{- end -}}

{{- /*
How the operator brings a changed Pod to the primary of a Cluster with followers:
switchover, or restart (the Pod is made again and stays the primary).
A switchover first uploads every segment the old primary kept, and the old Pod does
it, with the settings from before the change. Where the database does not archive,
that upload cannot succeed: the old primary never becomes a follower, the operator
waits for it before it changes any other Pod, and the upgrade that brings the archive
stands. So the primary restarts where the Cluster stands and has no archive, or the
operator does not report that archiving works. Without an archive the operator reports
ContinuousArchiving True as well, so the archive is asked for too. The first render
after archiving works gives switchover again; the change alone rolls no Pod.
*/ -}}
{{- define "bp-postgres.primaryUpdateMethod" -}}
{{- $method := "switchover" -}}
{{- if include "bp-postgres.backupOn" . -}}
{{- $namespace := include "bp-postgres.namespace" . -}}
{{- $cluster := include "bp-postgres.backupCluster" . -}}
{{- $live := lookup "postgresql.cnpg.io/v1" "Cluster" $namespace $cluster | default dict -}}
{{- $archives := false -}}
{{- if dig "spec" "backup" "barmanObjectStore" (dict) $live -}}
{{- range dig "status" "conditions" (list) $live -}}
{{- if and (eq .type "ContinuousArchiving") (eq .status "True") -}}{{- $archives = true -}}{{- end -}}
{{- end -}}
{{- end -}}
{{- if and $live (not $archives) -}}{{- $method = "restart" -}}{{- end -}}
{{- end -}}
{{- $method -}}
{{- end -}}

{{- /* The spec.env, spec.projectedVolumeTemplate and spec.backup blocks of the Cluster. The two variables of
     the environment make the S3 client of the archiver send and check a checksum only
     where the operation demands one: a newer client adds one to every upload, and an
     S3-compatible object store of a cloud may refuse it, so that nothing is archived.
     The projected volume makes an instance wait for the store's login: kubelet starts no
     container before the Secret and its key are there, and tries again by itself. The
     instance reads the login when it starts and not again until the Cluster changes, so
     one that starts first never archives. Only the region is mounted, never the key. */ -}}
{{- define "bp-postgres.backupSpec" -}}
{{- $secret := include "bp-postgres.backupValue" (dict "ctx" . "key" "objectStore.secretName") -}}
env:
  - name: AWS_REQUEST_CHECKSUM_CALCULATION
    value: when_required
  - name: AWS_RESPONSE_CHECKSUM_VALIDATION
    value: when_required
projectedVolumeTemplate:
  sources:
    - secret:
        name: {{ $secret | quote }}
        items:
          - key: s3-region
            path: archive-login/region
backup:
  retentionPolicy: {{ .Values.backup.retentionPolicy | default "30d" | quote }}
  barmanObjectStore:
    destinationPath: {{ include "bp-postgres.backupPath" . | quote }}
    serverName: {{ include "bp-postgres.cnpgArchiveName" . | quote }}
    endpointURL: {{ include "bp-postgres.backupValue" (dict "ctx" . "key" "objectStore.endpoint") | quote }}
    s3Credentials:
      accessKeyId:
        name: {{ $secret | quote }}
        key: s3-access-key
      secretAccessKey:
        name: {{ $secret | quote }}
        key: s3-secret-key
      region:
        name: {{ $secret | quote }}
        key: s3-region
{{- end -}}

{{- /*
═══════════════════════════════════════════════════════════════════════════
SVC-320 — capability Contexts of contract postgres v1
(platform/_capabilities/postgres.yaml). An entry of .Values.databases that
carries `capability` is a Context the install API wrote for a consumer:
  {name, capability: postgres, contract: v1, alias,
   consumer: {blueprint, application, namespace, mode},
   binding: {path: mounted/data/<namespace>/shared/binding-<alias>/e<N>}}
A binding for one service account (SEC-622) names it in consumer.serviceAccount
and lies at mounted/data/<namespace>/sa/<service account>/binding-<alias>/e<N>.
While a consumer moves, binding.previous holds the path its running pods read.
Every other entry is a database of the chart's own (ADR-0010) and keeps its
meaning: bp-postgres.legacyDatabases lists those, and every template that
reads name, owner, passwordSecret or reflect reads that list.
═══════════════════════════════════════════════════════════════════════════
*/ -}}
{{- define "bp-postgres.legacyDatabases" -}}
{{- $out := list -}}
{{- range (.Values.databases | default list) -}}
{{- if not (and (kindIs "map" .) (hasKey . "capability")) -}}
{{- $out = append $out . -}}
{{- end -}}
{{- end -}}
{{- toJson $out -}}
{{- end -}}

{{- /*
bp-postgres.capabilityContexts: the checked Contexts as a JSON list. Each
element: key (<namespace>/<name>/<alias>), name, alias, namespace, path,
role (the login role, which is also the database's name) and resource (the
name of its Database CR). A Context has one element per login: the binding at
binding.path and, during a move, the one at binding.previous. The login of a
shared binding is the role itself. A binding of one service account has a login
of its own, a member of the role, and its element carries login (its name),
database (the name of the Database CR) and a resource of its own: the list
keeps the two logins apart, so a dropped one is removed and the role, the
database and the other login stay. The render fails on an entry that is not a Context
of postgres v1, on a consumer outside the instance's namespace (the binding
Job writes from there, and OpenBao names the caller's namespace in the path
it may write), on a binding path that is not the consumer's own, on a Context
listed twice, on two Contexts of one alias (their consumers would share one
binding path, and each bind would overwrite the other's keys) and on a role that is a database or owner of a database of the
chart's own. The role is the entry name and a digest of the key, so two
consumers of one name never share a database; a name that would start with
a digit or pg_ gets the prefix c_.
*/ -}}
{{- define "bp-postgres.capabilityContexts" -}}
{{- $out := list -}}
{{- $seen := dict -}}
{{- $bound := dict -}}
{{- $dns := "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" -}}
{{- $ns := include "bp-postgres.namespace" . -}}
{{- $inst := include "bp-postgres.instanceName" . -}}
{{- $taken := dict -}}
{{- range (include "bp-postgres.legacyDatabases" . | fromJsonArray) -}}
{{- if kindIs "map" . }}{{ $_ := set $taken (toString .name) true }}{{ $_ := set $taken (toString .owner) true }}{{ end -}}
{{- end -}}
{{- range $i, $e := (.Values.databases | default list) -}}
{{- if and (kindIs "map" $e) (hasKey $e "capability") -}}
{{- $at := printf "bp-postgres: databases[%d]" $i -}}
{{- $name := toString ($e.name | default "") -}}
{{- if not (regexMatch $dns $name) }}{{ fail (printf "%s: name %q is not an Application name" $at $name) }}{{ end -}}
{{- if ne (toString ($e.capability | default "")) "postgres" }}{{ fail (printf "%s: capability %q, want postgres" $at (toString ($e.capability | default ""))) }}{{ end -}}
{{- if ne (toString ($e.contract | default "")) "v1" }}{{ fail (printf "%s: contract %q, want v1" $at (toString ($e.contract | default ""))) }}{{ end -}}
{{- $alias := toString ($e.alias | default "") -}}
{{- if not (regexMatch "^[a-z][a-z0-9-]{0,30}$" $alias) }}{{ fail (printf "%s: alias %q is not an alias" $at $alias) }}{{ end -}}
{{- $consumer := $e.consumer | default dict -}}
{{- if not (kindIs "map" $consumer) }}{{ fail (printf "%s: consumer is not a map" $at) }}{{ end -}}
{{- $cns := toString ($consumer.namespace | default "") -}}
{{- if ne $cns $ns }}{{ fail (printf "%s: consumer.namespace %q is not %s, the namespace of the instance: the binding Job writes the consumer's binding from there" $at $cns $ns) }}{{ end -}}
{{- $binding := $e.binding | default dict -}}
{{- if not (kindIs "map" $binding) }}{{ fail (printf "%s: binding is not a map" $at) }}{{ end -}}
{{- $account := toString ($consumer.serviceAccount | default "") -}}
{{- if and $account (not (regexMatch $dns $account)) }}{{ fail (printf "%s: consumer.serviceAccount %q is not a service account name" $at $account) }}{{ end -}}
{{- $path := toString ($binding.path | default "") -}}
{{- $where := ternary (printf "sa/%s" $account) "shared" (ne $account "") -}}
{{- if not (regexMatch (printf "^mounted/data/%s/%s/binding-%s/e[1-9][0-9]{0,8}$" $ns $where $alias) $path) -}}
{{- fail (printf "%s: binding.path %q is not mounted/data/%s/%s/binding-%s/e<N>" $at $path $ns $where $alias) -}}
{{- end -}}
{{- $paths := list $path -}}
{{- with $binding.previous -}}
{{- $old := toString . -}}
{{- if not (regexMatch (printf "^mounted/data/%s/(shared|sa/[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)/binding-%s/e[1-9][0-9]{0,8}$" $ns $alias) $old) -}}
{{- fail (printf "%s: binding.previous %q is not a binding path of alias %s in %s" $at $old $alias $ns) -}}
{{- end -}}
{{- if eq (dir $old) (dir $path) }}{{ fail (printf "%s: binding.previous %q is the binding of binding.path: a move goes to another service account" $at $old) }}{{ end -}}
{{- $paths = append $paths $old -}}
{{- end -}}
{{- $key := printf "%s/%s/%s" $ns $name $alias -}}
{{- if hasKey $seen $key }}{{ fail (printf "%s: the Context %s is listed twice" $at $key) }}{{ end -}}
{{- $_ := set $seen $key true -}}
{{- range $paths -}}
{{- $base := dir . -}}
{{- if hasKey $bound $base }}{{ fail (printf "%s: the Context %s is bound to %s, the binding of the Context %s: two consumers of one binding path read each other's credentials" $at $key $base (get $bound $base)) }}{{ end -}}
{{- $_ := set $bound $base $key -}}
{{- end -}}
{{- $role := printf "%s_%s" (trunc 52 $name | trimSuffix "-" | replace "-" "_") (sha256sum $key | trunc 8) -}}
{{- if regexMatch "^([0-9]|pg_)" $role }}{{ $role = printf "c_%s" $role }}{{ end -}}
{{- if hasKey $taken $role }}{{ fail (printf "%s: role and database %s of the Context %s is a database or owner of databases[] already" $at $role $key) }}{{ end -}}
{{- $_ := set $taken $role true -}}
{{- $resource := printf "%s-%s" (printf "%s-%s" $inst $name | trunc 54 | trimSuffix "-") (sha256sum $key | trunc 8) -}}
{{- range $paths -}}
{{- $el := dict "key" $key "name" $name "alias" $alias "namespace" $ns "path" . "role" $role "resource" $resource -}}
{{- if hasPrefix (printf "mounted/data/%s/sa/" $ns) . -}}
{{- $digest := sha256sum (printf "%s|%s" $key (index (splitList "/" .) 4)) | trunc 8 -}}
{{- $login := printf "%s_%s" (trunc 52 $name | trimSuffix "-" | replace "-" "_") $digest -}}
{{- if regexMatch "^([0-9]|pg_)" $login }}{{ $login = printf "c_%s" $login }}{{ end -}}
{{- if hasKey $taken $login }}{{ fail (printf "%s: login %s of the Context %s is a database or owner of databases[] already" $at $login $key) }}{{ end -}}
{{- $_ := set $taken $login true -}}
{{- $_ := set $el "login" $login -}}
{{- $_ := set $el "database" $resource -}}
{{- $_ := set $el "resource" (printf "%s-%s" (printf "%s-%s" $inst $name | trunc 54 | trimSuffix "-") $digest) -}}
{{- end -}}
{{- $out = append $out $el -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- toJson $out -}}
{{- end -}}

{{- /* The write host of the Context keys: the same three shapes as the
consumer host of templates/role-secrets.yaml (the region-local -rw, or the
ClusterMesh-global write alias wherever the render emits one). */ -}}
{{- define "bp-postgres.capabilityHost" -}}
{{- $ns := include "bp-postgres.namespace" . -}}
{{- if or (eq (include "bp-postgres.activeHotStandby" .) "true") (eq (include "bp-postgres.meshGlobalServices" .) "true") -}}
{{- printf "%s.%s.svc.cluster.local" (include "bp-postgres.writeServiceName" .) $ns -}}
{{- else -}}
{{- printf "%s-rw.%s.svc.cluster.local" (include "bp-postgres.instanceName" .) $ns -}}
{{- end -}}
{{- end -}}

{{- define "bp-postgres.bindingServiceAccount" -}}
{{- printf "%s-postgres-binding" (trunc 46 .Release.Name | trimSuffix "-") -}}
{{- end -}}

{{- /*
bp-postgres.bindingListenerTrust: the ConfigMap with the CA of OpenBao's TLS
listener that the binding Jobs mount, a mirror of its own per release
(openova.openbao.listenerTrust; capability-contexts.yaml renders it). Empty
where a Job dials no such listener: at stage both-clients-plain, and at an
address of capabilityBinding.openbao.addr, whose CA this chart does not know.
*/ -}}
{{- define "bp-postgres.bindingListenerTrust" -}}
{{- if and (not .Values.capabilityBinding.openbao.addr) (hasPrefix "https://" (include "openova.openbao.address" .)) -}}
{{- printf "%s-openbao-ca" (include "bp-postgres.bindingServiceAccount" .) -}}
{{- end -}}
{{- end -}}

{{- /*
bp-postgres.capabilityJob: the Job of one Context, which runs
`capability-probe bind` or `capability-probe remove` (core/cmd/capability-probe,
bind.go). Arguments: root (the chart context), ctx (an element of
bp-postgres.capabilityContexts), mode (bind or remove), name, hook (a Helm
hook or empty). Two projected tokens: one of audience openbao for the OpenBao
login of role postgres-binding (platform/openbao), one for the Kubernetes API,
through which the Job finds the primary and runs psql in it. A hook runs before
the release's own objects, so it mounts a trust ConfigMap of its own (-hook).
*/ -}}
{{- define "bp-postgres.capabilityJob" -}}
{{- $root := .root -}}
{{- $ctx := .ctx -}}
{{- $b := $root.Values.capabilityBinding -}}
{{- $inst := include "bp-postgres.instanceName" $root -}}
{{- $ns := include "bp-postgres.namespace" $root -}}
{{- $trust := include "bp-postgres.bindingListenerTrust" $root -}}
{{- if and $trust .hook -}}{{- $trust = printf "%s-hook" $trust -}}{{- end -}}
apiVersion: batch/v1
kind: Job
metadata:
  name: {{ .name }}
  namespace: {{ $ns }}
  labels:
    {{- include "bp-postgres.labels" $root | nindent 4 }}
    app.kubernetes.io/component: postgres-binding-{{ .mode }}
    catalyst.openova.io/context-database: {{ $ctx.role | quote }}
  {{- with .hook }}
  annotations:
    helm.sh/hook: {{ . }}
    helm.sh/hook-delete-policy: before-hook-creation,hook-succeeded
  {{- end }}
spec:
  backoffLimit: 3
  activeDeadlineSeconds: 600
  template:
    metadata:
      labels:
        {{- include "bp-postgres.labels" $root | nindent 8 }}
        app.kubernetes.io/component: postgres-binding-{{ .mode }}
        catalyst.openova.io/context-database: {{ $ctx.role | quote }}
    spec:
      restartPolicy: Never
      serviceAccountName: {{ include "bp-postgres.bindingServiceAccount" $root }}
      automountServiceAccountToken: false
      {{- with $b.imagePullSecrets }}
      imagePullSecrets:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      securityContext:
        runAsNonRoot: true
        runAsUser: 65534
        runAsGroup: 65534
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: binding
          image: {{ printf "%s:%s" $b.image.repository (toString $b.image.tag) | quote }}
          imagePullPolicy: {{ $b.image.pullPolicy | default "IfNotPresent" }}
          args:
            - {{ .mode }}
            - --context={{ $ctx.key }}
            - --binding-path={{ $ctx.path }}
            - --cluster={{ $inst }}
            - --namespace={{ $ns }}
            - --database={{ $ctx.role }}
            - --role={{ $ctx.login | default $ctx.role }}
            {{- if $ctx.login }}
            - --owner={{ $ctx.role }}
            {{- end }}
            {{- if eq .mode "bind" }}
            - --host={{ include "bp-postgres.capabilityHost" $root }}
            - --port=5432
            - --sslmode=require
            - --provider=bp-postgres
            {{- end }}
            - --openbao-addr={{ $b.openbao.addr | default (include "openova.openbao.address" $root) | trimSuffix "/" }}
            {{- if $trust }}
            - --openbao-ca-file=/etc/openbao-listener-ca/ca.crt
            {{- end }}
            - --openbao-auth-path={{ $b.openbao.kubernetesAuthPath }}
            - --openbao-role={{ $b.openbao.role }}
            - --wait={{ $b.wait }}
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: [ALL]
          resources:
            {{- toYaml $b.resources | nindent 12 }}
          volumeMounts:
            - name: openbao-token
              mountPath: /var/run/secrets/openbao
              readOnly: true
            - name: kube-api
              mountPath: /var/run/secrets/kube
              readOnly: true
            {{- if $trust }}
            - name: openbao-listener-ca
              mountPath: /etc/openbao-listener-ca
              readOnly: true
            {{- end }}
      volumes:
        {{- if $trust }}
        # The mirror holds no data until the reflector has copied the CA: the
        # key is named, so the Pod waits for it.
        - name: openbao-listener-ca
          configMap:
            name: {{ $trust }}
            items:
              - key: ca.crt
                path: ca.crt
        {{- end }}
        - name: openbao-token
          projected:
            sources:
              - serviceAccountToken:
                  audience: openbao
                  expirationSeconds: 600
                  path: token
        - name: kube-api
          projected:
            sources:
              - serviceAccountToken:
                  expirationSeconds: 3600
                  path: token
              - configMap:
                  name: kube-root-ca.crt
                  items:
                    - key: ca.crt
                      path: ca.crt
{{- end }}

{{- /*
═══════════════════════════════════════════════════════════════════════════
SEC-621: who may connect to the instance on 5432. The bindings are the one
source: databases[] (both forms) and databaseCredentials. Read by
networkpolicy.yaml and networkpolicy-singleton-operator-probe.yaml, and by
nothing else.
═══════════════════════════════════════════════════════════════════════════

bp-postgres.consumerNamespaces: the other namespaces a binding names, as a
sorted JSON list: where a credential is reflected to, the namespace of a
virtual cluster it is reflected through, and the namespace of a static login.
A binding of that kind names no release, so its whole namespace is admitted.
*/ -}}
{{- define "bp-postgres.consumerNamespaces" -}}
{{- $own := include "bp-postgres.namespace" . -}}
{{- $all := list -}}
{{- range (include "bp-postgres.legacyDatabases" . | fromJsonArray) -}}
{{- $reflect := .reflect | default dict -}}
{{- $all = concat $all ($reflect.namespaces | default list) -}}
{{- $all = append $all (($reflect.mangledTarget | default dict).vclusterNamespace | default "") -}}
{{- end -}}
{{- $creds := .Values.databaseCredentials | default dict -}}
{{- range ($creds.static | default list) }}{{ $all = append $all (.namespace | default "") }}{{ end -}}
{{- /* A dynamic login belongs to a service account of the release's namespace. */ -}}
{{- if $creds.dynamic }}{{ $all = append $all .Release.Namespace }}{{ end -}}
{{- without ($all | uniq) "" $own | sortAlpha | toJson -}}
{{- end -}}

{{- /*
bp-postgres.admittedReleases: the values of app.kubernetes.io/instance that
may connect from the instance's own namespace, as a sorted JSON list: this
release (its function test) and every bound Application. An Application's
release is its bare name where the Application owns no fan-out, else the name
the application controller gives the release of a cluster: HRNameFor
(core/controllers/application/internal/render/fanout.go) over the tokens of
clusterregistry.ReleaseTokens, then shortReleaseName (release_fence.go).
tests/bound-consumers-render.sh holds the names to these three, the long and
hashed ones too.
*/ -}}
{{- define "bp-postgres.admittedReleases" -}}
{{- $out := list .Release.Name -}}
{{- $apps := list -}}
{{- range (.Values.databases | default list) -}}
{{- $apps = concat $apps (list (.name | default "" | toString) (.owner | default "" | toString)) -}}
{{- /* A consumer that is no map: bp-postgres.capabilityContexts fails the render by name. */ -}}
{{- if kindIs "map" .consumer }}{{ $apps = append $apps (.consumer.application | default "" | toString) }}{{ end -}}
{{- end -}}
{{- range $app := without ($apps | uniq) "" -}}
{{- if le (len $app) 63 }}{{ $out = append $out $app }}{{ end -}}
{{- range $cluster := list "rtz-A" "rtz-B" "mgmt-A" "mgmt-B" "dmz-A" "dmz-B" -}}
{{- $name := printf "%s-%s" $app $cluster | lower -}}
{{- if gt (len $name) 63 -}}
{{- $name = printf "%s-%s" (regexReplaceAll "-+$" (trunc 57 $name) "") (printf "%s\x00%s" $app $cluster | sha256sum | trunc 5) -}}
{{- end -}}
{{- if gt (len $name) 53 }}{{ $name = printf "%s-%s" (trunc 40 $name) (sha256sum $name | trunc 12) }}{{ end -}}
{{- $out = append $out $name -}}
{{- end -}}
{{- end -}}
{{- $out | uniq | sortAlpha | toJson -}}
{{- end -}}

{{- /*
bp-postgres.boundServiceAccounts: the service accounts of the instance's own
namespace that hold a login of their own (databaseCredentials), as a sorted
JSON list. A Kubernetes NetworkPolicy cannot select by service account, so
only the Cilium policies read this list.
*/ -}}
{{- define "bp-postgres.boundServiceAccounts" -}}
{{- $own := include "bp-postgres.namespace" . -}}
{{- $creds := .Values.databaseCredentials | default dict -}}
{{- $sas := list -}}
{{- range ($creds.static | default list) }}{{ if eq (.namespace | default $own) $own }}{{ $sas = append $sas .serviceAccount }}{{ end }}{{ end -}}
{{- if eq .Release.Namespace $own }}{{ range ($creds.dynamic | default list) }}{{ $sas = append $sas .serviceAccount }}{{ end }}{{ end -}}
{{- $sas | uniq | sortAlpha | toJson -}}
{{- end -}}

{{- /*
bp-postgres.consumerPeers: the `from` peers of a Kubernetes NetworkPolicy.
The third one is an access session (core/controllers/access): a Pod of this
namespace that a sovereign-admin opened for a person, for a limited time.
*/ -}}
{{- define "bp-postgres.consumerPeers" -}}
{{- with include "bp-postgres.consumerNamespaces" . | fromJsonArray -}}
- namespaceSelector:
    matchExpressions:
      - key: kubernetes.io/metadata.name
        operator: In
        values: {{ toJson . }}
{{ end -}}
- podSelector:
    matchExpressions:
      - key: app.kubernetes.io/instance
        operator: In
        values: {{ include "bp-postgres.admittedReleases" . }}
- podSelector:
    matchLabels:
      access.openova.io/session: "true"
{{- end -}}

{{- /*
bp-postgres.consumerEndpoints: the same consumers, and both Clusters of the
instance, as the `fromEndpoints` of a CiliumNetworkPolicy. A selector of a
Kubernetes NetworkPolicy reaches Pods of its own cluster only; a Pod of the
other region is matched by its Cilium identity, never by an address. Takes
root and clusters, the operator and values of io.cilium.k8s.policy.cluster.
An element that names no namespace is held to the policy's own by Cilium.
*/ -}}
{{- define "bp-postgres.consumerEndpoints" -}}
{{- $clusters := printf "key: io.cilium.k8s.policy.cluster\n      operator: %s" .clusters.operator -}}
{{- with .clusters.values }}{{ $clusters = printf "%s\n      values: %s" $clusters (toJson .) }}{{ end -}}
{{- with include "bp-postgres.consumerNamespaces" .root | fromJsonArray -}}
- matchExpressions:
    - {{ $clusters }}
    - key: k8s:io.kubernetes.pod.namespace
      operator: In
      values: {{ toJson . }}
{{ end -}}
- matchExpressions:
    - {{ $clusters }}
    - key: app.kubernetes.io/instance
      operator: In
      values: {{ include "bp-postgres.admittedReleases" .root }}
- matchExpressions:
    - {{ $clusters }}
    - key: cnpg.io/cluster
      operator: In
      values: {{ list (include "bp-postgres.instanceName" .root) (include "bp-postgres.replicaName" .root) | toJson }}
- matchExpressions:
    - {{ $clusters }}
    - key: access.openova.io/session
      operator: Exists
{{- with include "bp-postgres.boundServiceAccounts" .root | fromJsonArray }}
- matchExpressions:
    - {{ $clusters }}
    - key: io.cilium.k8s.policy.serviceaccount
      operator: In
      values: {{ toJson . }}
{{- end }}
{{- end -}}
