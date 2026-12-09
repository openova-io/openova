{{/*
bp-postgres common helpers (ADR-0010, #3188).
*/}}

{{/* The data-instance (CNPG Cluster) name. */}}
{{- define "bp-postgres.instanceName" -}}
{{- default "postgres" .Values.instance.name -}}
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
machinery. Used to gate every primary-only template (the Database CRs,
the managed roles, the hub Secrets, the Application CR placement) so the
replica side renders ONLY the follower Cluster + its mesh stub + netpol.
*/}}
{{- define "bp-postgres.renderReplicaHalf" -}}
{{- if and (include "bp-postgres.activeHotStandby" .) (eq (include "bp-postgres.side" .) "replica") -}}true{{- end -}}
{{- end -}}

{{/*
The #4460 PRE-FLIP SECONDARY window (#6796): side=replica/secondary while the
cnpg-pair flip (crossRegion / active-hot-standby) has NOT landed on this region.

This is the exact complement of renderReplicaHalf on the secondary side: the
region is already stamped `secondary` from cloud-init, but $ahs is still false,
so cluster.yaml renders the THROWAWAY placeholder singleton `<instance>` Cluster
here (deliberate — #4460, #6016, #6114) and replica-cluster.yaml renders nothing
yet. Every template that must treat "a local Cluster named `<instance>` exists on
the secondary" differently from the post-flip shape keys off this helper. Named
once so the predicate is not re-derived in prose at each use site.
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
renders no role Secret and no hub connection copy. Kit slots 16a, 16c and 16d
set it from ConfigMap flux-system/bp-postgres-shared-retired, which the retire
gate (templates/retire-gate.yaml) writes only after the consumers run on their
static roles.
*/}}
{{- define "bp-postgres.rolesRetired" -}}
{{- if eq (toString (dig "retired" false (.Values.rolePasswords | default dict))) "true" -}}true{{- end -}}
{{- end -}}

{{/*
bp-postgres.staticRoles (SEC-292) — databaseCredentials.static, or none on a
pre-flip secondary (bp-postgres.preFlipSecondary): that region's placeholder
Cluster is thrown away at the cross-region flip and no consumer logs in to it
(they read the copies the primary region writes into this region's store), so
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
Region-B automatic DR promotion — active? (chart 0.2.18, #5623)

The shared-pg data instances render the EXACT bp-cnpg-pair split-side replica
shape but shipped NO region-local promoter, so on a region-A kill their region-B
replicas stayed `pg_is_in_recovery()=t` for the whole outage — keycloak and every
other platform database read-only, the auth path unrecoverable in region-B (hw292
G12, 2026-08-03). This gate renders the SAME proven bp-cnpg-pair dr-promoter shape
(templates/dr-promoter.yaml + the shared _dr-promoter-scripts.tpl partials) on this
side, so the survivor auto-promotes RPO=0 with the same false-promote guards.

TRUE only when ALL of (mirrors bp-cnpg-pair.autoPromoteActive exactly):
  - renderReplicaHalf            (active-hot-standby AND side=replica|secondary —
                                  the actor runs ON cluster-B, the half that
                                  survives a region-A kill)
  - autoPromote.enabled          (operator gate; default TRUE — absent key ⇒
                                  enabled, hasKey-guarded because sprig `default`
                                  swallows a literal `false`)
  - replication.mode == sync     (the anti-split-brain DATA FENCE: with
                                  synchronous_commit=remote_apply + FIRST 1 pinned
                                  to the cross-region replica, the old primary
                                  CANNOT durably commit while its sync standby is
                                  unreachable or diverged, so an automatic promote
                                  can never lose or fork committed data. async has
                                  no fence → the promoter does NOT render there.)
renderReplicaHalf is already false when the whole chart is disabled or singleton;
dr-promoter.yaml additionally guards on `ne (toString .Values.enabled) "false"`.

0.2.21 (#6149): the promoter no longer carries its own precondition set. Both DR
actors now ride the single SIDE-INDEPENDENT `bp-postgres.drPairCapable` gate
below, so it is structurally impossible for this chart to render a promoter on
cluster-B without rendering the matching failback on cluster-A. See
drPairCapable + assertDRPairSymmetry.
*/}}
{{- define "bp-postgres.autoPromoteActive" -}}
{{- include "bp-postgres.assertDRPairSymmetry" . -}}
{{- $topology := .Values.topology | default dict -}}
{{- $ap := dig "autoPromote" dict $topology -}}
{{- $apEnabled := true -}}
{{- if hasKey $ap "enabled" }}{{- $apEnabled = $ap.enabled -}}{{- end -}}
{{- if and (not (include "bp-postgres.contractActive" .)) (eq (include "bp-postgres.drPairCapable" .) "true") (eq (include "bp-postgres.side" .) "replica") $apEnabled -}}true{{- end -}}
{{- end -}}

{{/*
DR PAIR CAPABILITY — the SIDE-INDEPENDENT preconditions under which this pair
has an automatic DR chain at all (#6149, chart 0.2.21).

WHY THIS EXISTS — the #6149 defect, measured
--------------------------------------------
hw293 G12 region-kill (2026-08-11, dep a0077ba47e3720e5). Deployment census
after region-A returned:

    dr-promoter deployments in region B : 4   <- all four pairs
    dr-failback deployments in region A : 1   <- bp-cnpg-pair ONLY

`shared-pg` and `shared-pg-b` were left DUAL-WRITABLE on divergent timelines —
both sides `pg_is_in_recovery()=false`, different row counts of the same table,
neither following the other, nothing scheduled to ever reconcile them.
`shared-pg` carries keycloak, the authoritative identity store.

That is the SYMMETRIC half of #5623: #5623 added the promoter to this chart and
converted "does not fail over" into "fails over and never comes back" — strictly
worse, because a split-brain accepting writes on BOTH sides silently diverges
rather than simply being unavailable.

THE INVARIANT — a pair that can be PROMOTED must be able to FAIL BACK
---------------------------------------------------------------------
A promoter without a failback is not a partial feature; it is a data-integrity
hazard. So the two actors do NOT get independent precondition sets. Everything
STRUCTURAL is resolved once, here, side-independently, and BOTH actors gate on
it — the promoter (side=replica, cluster-B) and the failback (side=primary,
cluster-A). The two sides render in SEPARATE helm invocations, but the only
input that differs between them is `topology.side`, so this helper — which
never reads `side` — computes the same answer on both clusters. Rendering one
actor without the other is therefore not a thing the chart can express.

TRUE only when ALL of:
  - activeHotStandby          (the pair shape is on at all)
  - replication.mode == sync  (the anti-split-brain DATA FENCE. remote_apply +
                               FIRST 1 pinned to the cross-region replica means
                               the old primary cannot durably commit while its
                               sync standby is unreachable or diverged, so the
                               promote cannot fork committed data AND the
                               failback's "region-B's line ⊇ region-A's acked
                               history" premise holds. async has neither.)
  - clusterMesh.enabled AND crossRegionPeerClusters non-empty
                              (the cross-region probe path. The failback has
                               ALWAYS required this — without a positive
                               peer-writable proof it has no safe action at
                               all. The promoter required it too, in substance:
                               #5178's PRIMARY_LIVENESS_ENABLED is exactly
                               `clusterMesh AND peers`, and with it false the
                               promoter renders but can NEVER promote. Making
                               the requirement structural turns an actor that
                               was silently inert into one that is honestly
                               absent, and — the point — makes the promoter's
                               precondition set IDENTICAL to the failback's.)

SAFE AGAINST THE RUNTIME FLIP ORDER: catalyst-api stamps
SOVEREIGN_ENABLE_CNPG_PAIR and SOVEREIGN_PEER_CLUSTERMESH_NAMES in ONE merge
patch (handler/clustermesh.go patchOne — "Both keys land in ONE merge patch so
the CNP appears atomically with the crossRegion netpol half it gates"), so
crossRegion=true with peers=[] is not a window this chart is rendered through.
And where it is reachable at all, this gate FAILS CLOSED (no actors) rather than
erroring the render — a template `fail` there would break the atomic bootstrap-
kit apply and land ZERO HelmReleases, which is the trap clustermesh.go already
guards its region precondition against.
*/}}
{{- define "bp-postgres.drPairCapable" -}}
{{- $topology := .Values.topology | default dict -}}
{{- $peers := dig "networkPolicy" "crossRegionPeerClusters" (list) $topology -}}
{{- $meshOn := ne (toString (dig "clusterMesh" "enabled" true $topology)) "false" -}}
{{- if and (include "bp-postgres.activeHotStandby" .) (eq (dig "replication" "mode" "sync" $topology) "sync") $meshOn (gt (len $peers) 0) -}}true{{- end -}}
{{- end -}}

{{/*
Region-A automatic DR FAILBACK — active? (#6149, chart 0.2.21)

The exact mirror of autoPromoteActive: the SAME drPairCapable structural gate,
the OTHER side, and its own operator gate. The actor runs ON cluster-A, the half
being rejoined — by definition it only matters once region-A is back.
*/}}
{{- define "bp-postgres.failbackActive" -}}
{{- include "bp-postgres.assertDRPairSymmetry" . -}}
{{- $topology := .Values.topology | default dict -}}
{{- $fb := dig "failback" dict $topology -}}
{{- $fbEnabled := true -}}
{{- if hasKey $fb "enabled" }}{{- $fbEnabled = $fb.enabled -}}{{- end -}}
{{- if and (not (include "bp-postgres.contractActive" .)) (eq (include "bp-postgres.drPairCapable" .) "true") (eq (include "bp-postgres.side" .) "primary") $fbEnabled -}}true{{- end -}}
{{- end -}}

{{/*
THE PAIRING INVARIANT, enforced at the producer (#6149, chart 0.2.21).

drPairCapable makes the STRUCTURAL preconditions common to both actors, so the
only remaining way to render a promoter without a failback is for an operator to
switch exactly one of the two `enabled` gates off. That is a values mistake, not
a runtime state, and it must not render — it re-creates the hw293 geometry by
hand: region B promotes on a kill and region A comes back dual-writable forever.

So it FAILS THE RENDER, loudly, naming both keys. Unlike the structural gate this
`fail` is reachable ONLY from a hand-edited values file — never from a substitute
the bootstrap-kit stamps (16a/16c/16d set neither key; the chart defaults are
both true) — so it cannot wedge an atomic bootstrap-kit apply.

Both directions are refused. `failback.enabled=false` with a live promoter is the
#6149 hazard itself. `autoPromote.enabled=false` with a live failback is the
inverse trap: an actor armed to demote region A on a peer-ahead proof, with
nothing that could ever legitimately produce one — the only way its peer goes
ahead is an operator promoting region B by hand mid-incident, and it would then
demote + re-clone region A underneath them.
*/}}
{{- define "bp-postgres.assertDRPairSymmetry" -}}
{{- $topology := .Values.topology | default dict -}}
{{- $ap := dig "autoPromote" dict $topology -}}
{{- $apEnabled := true -}}
{{- if hasKey $ap "enabled" }}{{- $apEnabled = $ap.enabled -}}{{- end -}}
{{- $fb := dig "failback" dict $topology -}}
{{- $fbEnabled := true -}}
{{- if hasKey $fb "enabled" }}{{- $fbEnabled = $fb.enabled -}}{{- end -}}
{{- if and (eq (include "bp-postgres.drPairCapable" .) "true") (ne (toString $apEnabled) (toString $fbEnabled)) -}}
{{- fail (printf "bp-postgres: DR PAIRING INVARIANT VIOLATED — topology.autoPromote.enabled=%v but topology.failback.enabled=%v. A pair that can be PROMOTED must be able to FAIL BACK, and vice versa; the two are one feature. Shipping only the promoter is #6149: on the hw293 G12 region-kill (2026-08-11) region B promoted and region A came back a writable primary on a divergent timeline with nothing scheduled to reconcile them — shared-pg (which carries keycloak) and shared-pg-b were left permanently DUAL-WRITABLE. Shipping only the failback is the inverse trap: an actor armed to demote and re-clone region A on a peer-ahead proof that only a hand-promotion could produce. Set BOTH to the same value." $apEnabled $fbEnabled) -}}
{{- end -}}
{{- end -}}

{{/*
DEMOTED (rejoin) shape — active? (#6149, chart 0.2.21)

TRUE when this install is the active-hot-standby PRIMARY half AND
`topology.demoted` is set — the region-A rejoin after a region-kill promote.
The dr-failback actor drives this through the DURABLE SOURCE SEAM: it patches
the bootstrap-kit Kustomization's per-instance demotion substitute, kustomize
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

For the bootstrap-kit shared instances (slots 16c/16d — NOT 16a: shared-pg
holds Gitea's own database, which a Gitea-commit transition cannot move) it is
delivered per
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

UNDER THE CONTRACT the imperative seams stay OFF: dr-promoter / dr-failback
(they patch the bootstrap-kit Kustomization), the topology.demoted /
topology.promoted reshapes, and the chart's own Continuum CR (the region file
carries it).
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
s3://<bucket>/database/<region>/<namespace>/<cluster>/, and a ScheduledBackup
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

{{- /* The spec.backup block of the Cluster. */ -}}
{{- define "bp-postgres.backupSpec" -}}
{{- $secret := include "bp-postgres.backupValue" (dict "ctx" . "key" "objectStore.secretName") -}}
backup:
  retentionPolicy: {{ .Values.backup.retentionPolicy | default "30d" | quote }}
  barmanObjectStore:
    destinationPath: {{ printf "s3://%s/database/%s/%s" (include "bp-postgres.backupValue" (dict "ctx" . "key" "objectStore.bucket")) (include "bp-postgres.backupValue" (dict "ctx" . "key" "region")) (include "bp-postgres.namespace" .) | quote }}
    serverName: {{ include "bp-postgres.backupCluster" . | quote }}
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
name of its Database CR). The render fails on an entry that is not a Context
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
{{- $path := toString ($binding.path | default "") -}}
{{- if not (regexMatch (printf "^mounted/data/%s/shared/binding-%s/e[1-9][0-9]{0,8}$" $ns $alias) $path) -}}
{{- fail (printf "%s: binding.path %q is not mounted/data/%s/shared/binding-%s/e<N>" $at $path $ns $alias) -}}
{{- end -}}
{{- $key := printf "%s/%s/%s" $ns $name $alias -}}
{{- if hasKey $seen $key }}{{ fail (printf "%s: the Context %s is listed twice" $at $key) }}{{ end -}}
{{- $_ := set $seen $key true -}}
{{- $base := printf "mounted/data/%s/shared/binding-%s" $ns $alias -}}
{{- if hasKey $bound $base }}{{ fail (printf "%s: the Context %s is bound to %s, the binding of the Context %s: two consumers of one binding path read each other's credentials" $at $key $base (get $bound $base)) }}{{ end -}}
{{- $_ := set $bound $base $key -}}
{{- $role := printf "%s_%s" (trunc 52 $name | trimSuffix "-" | replace "-" "_") (sha256sum $key | trunc 8) -}}
{{- if regexMatch "^([0-9]|pg_)" $role }}{{ $role = printf "c_%s" $role }}{{ end -}}
{{- if hasKey $taken $role }}{{ fail (printf "%s: role and database %s of the Context %s is a database or owner of databases[] already" $at $role $key) }}{{ end -}}
{{- $_ := set $taken $role true -}}
{{- $resource := printf "%s-%s" (printf "%s-%s" $inst $name | trunc 54 | trimSuffix "-") (sha256sum $key | trunc 8) -}}
{{- $out = append $out (dict "key" $key "name" $name "alias" $alias "namespace" $ns "path" $path "role" $role "resource" $resource) -}}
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
bp-postgres.capabilityJob: the Job of one Context, which runs
`capability-probe bind` or `capability-probe remove` (core/cmd/capability-probe,
bind.go). Arguments: root (the chart context), ctx (an element of
bp-postgres.capabilityContexts), mode (bind or remove), name, hook (a Helm
hook or empty). Two projected tokens: one of audience openbao for the OpenBao
login of role postgres-binding (platform/openbao), one for the Kubernetes API,
through which the Job finds the primary and runs psql in it.
*/ -}}
{{- define "bp-postgres.capabilityJob" -}}
{{- $root := .root -}}
{{- $ctx := .ctx -}}
{{- $b := $root.Values.capabilityBinding -}}
{{- $inst := include "bp-postgres.instanceName" $root -}}
{{- $ns := include "bp-postgres.namespace" $root -}}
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
            - --role={{ $ctx.role }}
            {{- if eq .mode "bind" }}
            - --host={{ include "bp-postgres.capabilityHost" $root }}
            - --port=5432
            - --sslmode=require
            - --provider=bp-postgres
            {{- end }}
            - --openbao-addr={{ $b.openbao.addr | trimSuffix "/" }}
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
      volumes:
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
