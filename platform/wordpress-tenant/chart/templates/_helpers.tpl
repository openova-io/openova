{{/*
Public host (ADR-0015 D2/D7, Refs #7067): `gateway.host` when set explicitly,
else the hostname the application-controller resolved for the Blueprint's
launch-default (else first) public endpoint, rendered as `openova.endpoints`
by the same resolver catalyst-api reports from — so the route serves exactly
the host the console advertises. Empty ⇒ no HTTPRoute.
*/}}
{{- define "bp-wordpress-tenant.publicHost" -}}
{{- $explicit := .Values.gateway.host | default "" -}}
{{- if $explicit -}}{{ include "bp-wordpress-tenant.ownHost" (dict "host" $explicit "value" "gateway.host") }}{{- else -}}
{{- $eps := dig "openova" "endpoints" (list) (.Values | toJson | fromJson) -}}
{{- $pick := "" -}}
{{- range $eps -}}{{- if and (not $pick) .launchDefault .hostname -}}{{- $pick = .hostname -}}{{- end -}}{{- end -}}
{{- range $eps -}}{{- if and (not $pick) .hostname -}}{{- $pick = .hostname -}}{{- end -}}{{- end -}}
{{- if $pick -}}{{ include "bp-wordpress-tenant.ownHost" (dict "host" $pick "value" "openova.endpoints") }}{{- end -}}
{{- end -}}
{{- end -}}

{{/*
CNPG base name (ADR-0015 D2, Refs #7067). Resolution:
  1. `database.cnpgClusterName` when set explicitly (operator pin, legacy installs);
  2. `<openova.application.name>-db` when the application-controller renders the
     Application identity — region-independent and unique per app, so two
     WordPress Applications in one namespace never share a CNPG Cluster,
     mesh Service or shared-secret path;
  3. `wordpress-db`, the historical default, for a bare install without the contract.
*/}}
{{- define "bp-wordpress-tenant.cnpgBase" -}}
{{- $explicit := .Values.database.cnpgClusterName | default "" -}}
{{- $app := dig "openova" "application" "name" "" (.Values | toJson | fromJson) -}}
{{- if $explicit -}}{{ $explicit }}{{- else if $app -}}{{ printf "%s-db" $app }}{{- else -}}wordpress-db{{- end -}}
{{- end -}}

{{/*
Expand the name of the chart.
*/}}
{{- define "bp-wordpress-tenant.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "bp-wordpress-tenant.fullname" -}}
{{- $app := dig "openova" "application" "name" "" (.Values | toJson | fromJson) -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else if $app }}
{{- /* ADR-0015 D2 (Refs #7067): under the topology contract every region
       renders the SAME object names, from the Application identity — not
       from the per-region release name (<app>-rtz-a / -rtz-b). Cilium merges
       mesh-global Services BY NAME: with per-region names the non-primary
       region's route had 0 backends after a Primary move and answered 503
       (live hw307 run 9). */ -}}
{{- printf "%s-%s" $app (default .Chart.Name .Values.nameOverride) | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Common labels — required by docs/BLUEPRINT-AUTHORING.md §14 and by the
Catalyst projector to track resources back to the Blueprint.
*/}}
{{- define "bp-wordpress-tenant.labels" -}}
{{- include "bp-wordpress-tenant.labelsManagedBy" (dict "root" . "managedBy" .Release.Service) }}
{{- end }}

{{/*
Labels of a hook Job. The helm-controller creates a hook Job, and the
cluster's `flux-managed` admission policy admits a Job only with
`app.kubernetes.io/managed-by: flux`; a refused hook fails the release and
rolls it back (#4220). A hook Job includes this helper INSTEAD of
bp-wordpress-tenant.labels and never writes the label itself: a label key that
stands twice in one mapping is refused by the strict parse of the helm
controller's post-render step (SVC-610, tests/unique-mapping-keys.sh).
*/}}
{{- define "bp-wordpress-tenant.hookJobLabels" -}}
{{- include "bp-wordpress-tenant.labelsManagedBy" (dict "root" . "managedBy" "flux") }}
{{- end }}

{{/*
The one place that writes the common label keys. Called with
(dict "root" $ "managedBy" <value>) by the two helpers above only.
*/}}
{{- define "bp-wordpress-tenant.labelsManagedBy" -}}
{{- $managedBy := .managedBy }}
{{- with .root -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ include "bp-wordpress-tenant.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ $managedBy }}
catalyst.openova.io/blueprint: bp-wordpress-tenant
{{- with (include "openova.topology.labels" .) }}
{{ . }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Selector labels.
*/}}
{{- define "bp-wordpress-tenant.selectorLabels" -}}
app.kubernetes.io/name: {{ include "bp-wordpress-tenant.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
ServiceAccount name.
*/}}
{{- define "bp-wordpress-tenant.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "bp-wordpress-tenant.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
WordPress image reference, with optional `global.imageRegistry` rewrite
for Sovereign Harbor proxy-cache. Returns
`{registry/}repository:tag@digest` (digest omitted when empty).

#4152 — host-qualified-repository skip:
  The chart's WordPress runtime image is now the custom
  `ghcr.io/openova-io/openova/wordpress-tenant-pg` build (official image +
  the pg4wp-required `pdo_pgsql`/`pgsql` extensions). That repository ALREADY
  carries a registry host. When `.Values.wordpress.image.repository` is
  host-qualified (its first "/"-segment contains a "." or ":", e.g.
  "ghcr.io/..."), this helper honours it VERBATIM and does NOT prepend
  `global.imageRegistry` — otherwise a harbor `global.imageRegistry` overlay
  would emit a double-registry ref like
  `harbor.openova.io/ghcr.io/openova-io/openova/wordpress-tenant-pg`, which is
  unpullable. On a Sovereign the containerd registry mirror already rewrites
  ghcr.io -> harbor.openova.io/proxy-ghcr transparently, so no chart-side
  prefix is needed for ghcr images (same model as build-bp-huawei-evs-csi).
  A BARE repository (the legacy dockerhub `wordpress`) is still prefixed by
  `global.imageRegistry` when set, byte-identical to the prior behaviour.
  Mirrors the canonical `bp-sso-bridge.image` host-qualified skip (#2940).
*/}}
{{- define "bp-wordpress-tenant.wordpressImage" -}}
{{- $reg := .Values.global.imageRegistry | default "" -}}
{{- $repo := .Values.wordpress.image.repository -}}
{{- $tag := .Values.wordpress.image.tag -}}
{{- $digest := .Values.wordpress.image.digest | default "" -}}
{{- $firstSeg := first (splitList "/" $repo) -}}
{{- $hostQualified := or (contains "." $firstSeg) (contains ":" $firstSeg) -}}
{{- $base := $repo -}}
{{- if and $reg (not $hostQualified) -}}
{{- $base = printf "%s/%s" $reg $repo -}}
{{- end -}}
{{- if $digest -}}
{{- printf "%s:%s@%s" $base $tag $digest -}}
{{- else -}}
{{- printf "%s:%s" $base $tag -}}
{{- end -}}
{{- end -}}

{{/*
Resolved ingress host. Templates `wordpress.<orgDomain>` when
`ingress.host` is empty; otherwise returns the operator-supplied host
verbatim. The `orgDomain` placeholder default in values.yaml ensures
the smoke-render pass succeeds; per-Sovereign overlays MUST override.
#4139: was `.Values.smeDomain` — a dead key after the #3985 SME→Organization
rename moved the values.yaml default to `orgDomain`, so the host-derivation
fallback rendered `wordpress.<no value>`. (Live HRs always set ingress.host
explicitly, so this only bit the chart-default render path.)
*/}}
{{- define "bp-wordpress-tenant.ingressHost" -}}
{{- $public := include "bp-wordpress-tenant.publicHost" . -}}
{{- if .Values.ingress.host -}}
{{- .Values.ingress.host -}}
{{- else if $public -}}
{{- $public -}}
{{- else -}}
{{- printf "wordpress.%s" .Values.orgDomain -}}
{{- end -}}
{{- end -}}

{{/*
─── Topology (ADR-0015 D2) ──────────────────────────────────────────────
The chart consumes ONLY the shared contract `openova.topology.{mode,self,
primary,peers}` through the topology-lib library (platform/topology-lib).
Each region's HelmRelease sets `self` to that region and the release
renders ONLY its own half: one CNPG Cluster, named per region.

Supported modes: singleton | active-passive | active-hot-standby. For
WordPress the two multi-region modes render the SAME shape (see
cnpg-cluster.yaml + deployment.yaml): a synchronous CNPG distributed
topology, WordPress serving only in the primary region. active-active is
refused — WordPress is a single-writer application.

Contract ABSENT ⇒ the pre-contract single-region render (one Cluster named
`database.cnpgClusterName`, no replication fields), byte-for-byte the
singleton shape every existing install has.

REMOVED in 0.5.0: `database.mode` and `pg.activeHotStandby.*`. They rendered
both CNPG halves into ONE release/cluster separated only by node affinity —
the replica was unschedulable in region A for 58 days on hw307 and, with
`dataDurability: required`, every write blocked. Setting either now FAILS the
render with the migration instruction instead of silently dropping HA.
*/}}
{{- define "bp-wordpress-tenant.topology" -}}
{{- $pg := .Values.pg | default dict -}}
{{- $ahs := $pg.activeHotStandby | default dict -}}
{{- if or $ahs.enabled (ne (dig "mode" "" (.Values.database | default dict) | toString) "") -}}
{{- fail "bp-wordpress-tenant 0.5.0 (ADR-0015 D2): `database.mode` and `pg.activeHotStandby.*` are REMOVED. Express placement through the shared contract instead — one HelmRelease per region with `openova.topology: {mode: active-passive|active-hot-standby, self: <this region-id>, primary: <primary region-id>, peers: [<other region-ids>]}` (see platform/wordpress-tenant/chart/README.md §Migration). Remove database.mode / pg.activeHotStandby from the values." -}}
{{- end -}}
{{- include "openova.topology.assertMode" (dict "ctx" . "supported" (list "singleton" "active-passive" "active-hot-standby")) -}}
{{- include "openova.topology.get" . -}}
{{- end -}}

{{/* "true" when this release renders the Primary / serving half. */}}
{{- define "bp-wordpress-tenant.isPrimary" -}}
{{- if (include "bp-wordpress-tenant.topology" . | fromJson).isPrimary -}}true{{- end -}}
{{- end -}}

{{/* "true" when the contract declares a multi-region mode. */}}
{{- define "bp-wordpress-tenant.multiRegion" -}}
{{- if (include "bp-wordpress-tenant.topology" . | fromJson).multiRegion -}}true{{- end -}}
{{- end -}}

{{/*
Per-region CNPG Cluster names — JSON {self, primary, peers[], source}.

NAMING SCHEME: `<database.cnpgClusterName>-<sha256(region-id)[0:8]>`, e.g.
`wordpress-db-` + first 8 hex of sha256("hw-me-east-215-a-rtz-prod"). Stable
(a pure function of the region id), DNS-safe, ≤ 50 chars (the CNPG Cluster
name ceiling; the base is truncated to 41), unique per region, and computable
by any orchestrator without the chart. The contract-absent render keeps the
bare `database.cnpgClusterName`.

`database.topology.clusterNames` (region-id → name) overrides the derived
name — the migration seam that lets an existing Cluster keep its name (and
its data) when its release adopts the contract.
*/}}
{{- define "bp-wordpress-tenant.dbNames" -}}
{{- $_ := include "bp-wordpress-tenant.topology" . -}}
{{- include "openova.topology.memberNames" (dict "ctx" . "base" (include "bp-wordpress-tenant.cnpgBase" .) "overrides" (dig "topology" "clusterNames" dict (.Values.database | toJson | fromJson))) -}}
{{- end -}}

{{/* THIS region's CNPG Cluster name. */}}
{{- define "bp-wordpress-tenant.cnpgSelfName" -}}
{{- (include "bp-wordpress-tenant.dbNames" . | fromJson).self -}}
{{- end -}}

{{/*
Shared Secrets of a multi-region topology — the SAME bytes in every region:
  replicationCA  — `ca.crt` + `ca.key`; every member pins it as
                   `spec.certificates.clientCASecret`, so CNPG issues each
                   member's `<cluster>-replication` streaming client cert from
                   ONE CA and every member accepts every other member's stream.
  appCredentials — `kubernetes.io/basic-auth` (`username`, `password`) for the
                   WordPress DB owner, used by `bootstrap.{initdb,pg_basebackup}.secret`.
                   The role password lives in the replicated database, so every
                   region must hold the same password or WordPress cannot log in
                   after a primary move. Since SEC-213 it is the store value of
                   `bp-wordpress-tenant.dbOwner` in every mode, one region too.
*/}}
{{- define "bp-wordpress-tenant.replicationCASecret" -}}
{{- dig "topology" "sharedSecrets" "replicationCA" "" (.Values.database | toJson | fromJson) | default (printf "%s-replication-ca" (include "bp-wordpress-tenant.cnpgBase" .)) -}}
{{- end -}}

{{/*
Secret-store path prefix of the shared material (0.5.1, Refs #7067). Keyed on
the PAIR identity `<namespace>/<cnpgClusterName>` — identical in every region.
NOT the release name: each region's HelmRelease is `<app>-<cluster>`, so a
release-keyed path differs per region and no peer ever finds it (the 0.5.0
default had exactly that defect).
*/}}
{{- define "bp-wordpress-tenant.sharedSecretsPrefix" -}}
{{- dig "topology" "sharedSecrets" "externalSecret" "remoteKeyPrefix" "" (.Values.database | toJson | fromJson) | default (printf "openova/apps/%s/%s" (include "bp-wordpress-tenant.cnpgNamespace" .) (include "bp-wordpress-tenant.cnpgBase" .)) -}}
{{- end -}}

{{- define "bp-wordpress-tenant.appCredentialsSecret" -}}
{{- dig "topology" "sharedSecrets" "appCredentials" "" (.Values.database | toJson | fromJson) | default (printf "%s-app-credentials" (include "bp-wordpress-tenant.cnpgBase" .)) -}}
{{- end -}}

{{/*
CNPG namespace — defaults to .Release.Namespace if the
operator left `database.cluster.namespace` empty.
*/}}
{{- define "bp-wordpress-tenant.cnpgNamespace" -}}
{{- default .Release.Namespace .Values.database.cluster.namespace -}}
{{- end -}}

{{/*
The database owner password (SEC-213): one value of the secret store, through
platform/secrets-lib (templates/generated-secrets.yaml). JSON {name, path,
secrets}:
  name     the value's name and the name of the Secret the database operator
           reads (appCredentials): the PAIR identity, the same in every
           region and one per Application, so two Applications in one
           Organization namespace never share it;
  path     where the CSI driver reads the copy the WordPress pods mount
           in several regions (bp-wordpress-tenant.dbLogin),
           mounted/data/<ns>/sa/<service account>/<name>/e<epoch>;
  secrets  the generatedSecrets map of the library: a synced value (class U
           register entry wordpress-db-owner, removal SEC-291), seeded from the
           Secret that holds it today (one region: CNPG's own <cluster>-app;
           several: the shared appCredentials Secret), with the Secret type
           and keys the database operator reads; in several regions also one
           mounted copy for the service account of the WordPress pods and
           Jobs. In one region the owner is declared login false (SEC-290),
           so its Secret opens no session and no pod reads it.
The Secret must sit where the pods mount the copy: a database namespace other
than the release's fails the render. A pair of several regions is first held
to validatePromotion, which cnpg-cluster.yaml renders after this template, so
a continuum pair still fails with the Continuum-visibility reason.
*/}}
{{- define "bp-wordpress-tenant.dbOwner" -}}
{{- $ns := include "bp-wordpress-tenant.cnpgNamespace" . -}}
{{- if ne $ns .Release.Namespace -}}
{{- if include "bp-wordpress-tenant.multiRegion" . }}{{ include "bp-wordpress-tenant.validatePromotion" . }}{{ end -}}
{{- fail (printf "database.cluster.namespace=%q is not the release's namespace %q: the database owner password is a value of the release's namespace (SEC-213), which the WordPress pods mount and the database operator reads there" $ns .Release.Namespace) -}}
{{- end -}}
{{- $name := include "bp-wordpress-tenant.appCredentialsSecret" . -}}
{{- $sa := include "bp-wordpress-tenant.serviceAccountName" . -}}
{{- $o := .Values.database.ownerPassword | default dict -}}
{{- $epoch := int ($o.epoch | default 1) -}}
{{- $seed := printf "%s-app" (include "bp-wordpress-tenant.cnpgSelfName" .) -}}
{{- if include "bp-wordpress-tenant.multiRegion" . }}{{ $seed = $name }}{{ end -}}
{{- $tpl := dict "type" "kubernetes.io/basic-auth" "labels" (dict "cnpg.io/reload" "true") "data" (dict "username" (toString (.Values.database.cluster.owner | default "wordpress")) "password" "{{ .password }}") -}}
{{- $value := dict "delivery" "synced" "registerId" "wordpress-db-owner" "epoch" $epoch "length" 32 "symbols" 0 "seedFrom" (dict "name" $seed "key" "password") "template" $tpl -}}
{{- /* SEC-290: one region logs in as the static role (dbLogin), so no pod reads the owner's password: no mounted copy. */ -}}
{{- if not (include "bp-wordpress-tenant.staticLogin" .) }}{{ $_ := set $value "mountedCopies" (list (dict "serviceAccount" $sa)) }}{{ end -}}
{{- dict "name" $name "path" (printf "mounted/data/%s/sa/%s/%s/e%d" $ns $sa $name $epoch) "secrets" (dict $name $value) | toJson -}}
{{- end -}}

{{/*
"true" when the WordPress pods and Jobs log in as the static role of the
database engine (SEC-290): one region (no multi-region contract) and the
chart's own CNPG Cluster. Several regions keep the owner's login of SEC-213
until the engine owns a static role across a region switch (SEC-291).
*/}}
{{- define "bp-wordpress-tenant.staticLogin" -}}
{{- if and (not (include "bp-wordpress-tenant.multiRegion" .)) .Values.database.cluster.enabled -}}true{{- end -}}
{{- end -}}

{{/*
The database login of the WordPress pods and Jobs, JSON {static, user, owner,
database, sa, path}:
  static   bp-wordpress-tenant.staticLogin;
  user     the role they log in as: with static the role <owner>_app of the
           database engine (SEC-290), declared in the Cluster's managed.roles
           with login, no passwordSecret and inRoles [owner]; OpenBao sets and
           rotates its password, and the binder sets its sessions' role to the
           owner, so what WordPress creates belongs to the owner. Else the
           owner (SEC-213);
  path     what the SecretProviderClass reads, key password: with static
           db/static-creds/<ns>.<service account>.<database>, else the owner's
           mounted copy of bp-wordpress-tenant.dbOwner.
The owner and the database are names of PostgreSQL roles and databases
([a-z_][a-z0-9_]*; the owner at most 59 characters, so <owner>_app fits 63).
*/}}
{{- define "bp-wordpress-tenant.dbLogin" -}}
{{- $owner := toString (.Values.database.cluster.owner | default "wordpress") -}}
{{- $db := toString (.Values.database.cluster.database | default "wordpress") -}}
{{- $sa := include "bp-wordpress-tenant.serviceAccountName" . -}}
{{- $static := eq (include "bp-wordpress-tenant.staticLogin" .) "true" -}}
{{- if $static -}}
{{- if or (gt (len $owner) 59) (not (regexMatch "^[a-z_][a-z0-9_]*$" $owner)) }}{{ fail (printf "database.cluster.owner=%q: the owner is a PostgreSQL role, [a-z_][a-z0-9_]* of at most 59 characters (its login role is <owner>_app, SEC-290)" $owner) }}{{ end -}}
{{- if or (gt (len $db) 50) (not (regexMatch "^[a-z_][a-z0-9_]*$" $db)) }}{{ fail (printf "database.cluster.database=%q is not a database name the database engine takes ([a-z_][a-z0-9_]*, at most 50 characters)" $db) }}{{ end -}}
{{- dict "static" true "user" (printf "%s_app" $owner) "owner" $owner "database" $db "sa" $sa "path" (printf "db/static-creds/%s.%s.%s" (include "bp-wordpress-tenant.cnpgNamespace" .) $sa $db) | toJson -}}
{{- else -}}
{{- dict "static" false "user" $owner "owner" $owner "database" $db "sa" $sa "path" (include "bp-wordpress-tenant.dbOwner" . | fromJson).path | toJson -}}
{{- end -}}
{{- end -}}

{{/* The mount of the database password in a WordPress pod or Job (SEC-213; the static role's since SEC-290). */}}
{{- define "bp-wordpress-tenant.dbPasswordFile" -}}
/var/run/secrets/openova/db-password
{{- end -}}

{{/*
CNPG `-rw` Service of THIS region's Cluster. WordPress runs only where this
Cluster is the primary (deployment.yaml), so `-rw` is always writable when a
Pod uses it — no cross-region DB round-trips.
*/}}
{{- define "bp-wordpress-tenant.cnpgRwHost" -}}
{{- printf "%s-rw.%s.svc.cluster.local" (include "bp-wordpress-tenant.cnpgSelfName" .) (include "bp-wordpress-tenant.cnpgNamespace" .) -}}
{{- end -}}

{{/*
#5623 — a multi-region pair MUST DECLARE ITS PROMOTION MECHANISM.

Under ADR-0015 a promotion is a Git commit of `openova.topology.primary` (plus,
for a planned move, `database.topology.promotionToken`) to the region files.
Two mechanisms make that commit; this chart itself makes none:

  continuum - ADR-0015 D8. The Continuum the application-controller renders
              into every region file of this Application (bp-continuum, slot
              62, running in EVERY region) commits the move phase by phase:
              the old primary's file first (CNPG demotes it and publishes
              status.demotionToken), then the new primary's file with
              `primary` + `promotionToken`, then the peers. On an UNPLANNED
              region loss the survivor commits `primary` without a token only
              when the Continuum's spec.transition.autoPromoteOnRegionLoss is
              true (default false: the loss is reported, never acted on).
  manual    - the sovereign-admin commits `openova.topology.primary=<survivor>`.

The chart must render NOTHING that fights those commits: no promoter, no
Continuum or Lease of its own, no hook that patches a Cluster. The render is a
pure function of the committed fields (primary, promotionToken and, on the
writer, peerStandby), so on a standby the declaration changes only the stamp
below (scripts/check-dr-pairs-declare-promotion.sh diffs the renders).
Under `continuum` the CNPG Cluster must also stay where Continuum observes it:
the release namespace, labelled app.kubernetes.io/instance=<release>
(core/controllers/continuum/internal/observe). Empty FAILS; `dr-promoter`
fails closed (this chart ships no promoter Deployment). The value is stamped on
every non-primary Cluster CR (`catalyst.openova.io/dr-promotion-mechanism`).
*/}}
{{- define "bp-wordpress-tenant.drPromotionMechanism" -}}
{{- dig "topology" "promotion" "mechanism" "" (.Values.database | toJson | fromJson) | toString | trim -}}
{{- end -}}

{{/*
Where a write is confirmed (ADR-0054): the rule of bp-postgres and
bp-cnpg-pair for the website's database. It holds when the replication is
synchronous, one standby is asked for, there is exactly one peer region
(Continuum follows one), and a region has one or at least three instances:
with two, one restart of the only local standby would stop every write.
Otherwise the render is the one from before the rule.

  peerRuleBase  the conditions but the number of instances
  dbInstances   instances of one region: database.topology.haInstances where
                peerRuleBase holds, else database.cluster.instances. The
                platform tops up to three and no further: nobody is billed
                for what it adds, and the plan's quota is credited for two.
                More come from database.cluster.instances, all metered
  peerRule      the whole rule; stamped as openova.io/peer-standby-rule
  peerStandby   a write waits for the peer region: the mark
                database.topology.peerStandby, written by Continuum alone.
                With promotion `manual` nobody writes a mark, so the write
                always waits for the peer, as it did before the rule
*/}}
{{- define "bp-wordpress-tenant.peerRuleBase" -}}
{{- $t := include "openova.topology.get" . | fromJson -}}
{{- $r := dig "topology" "replication" dict (.Values.database | toJson | fromJson) -}}
{{- if and $t.multiRegion (eq (len (default list $t.peers)) 1) (eq ($r.mode | default "sync") "sync") (eq (int (dig "sync" "numSync" 1 $r)) 1) -}}true{{- end -}}
{{- end -}}
{{- define "bp-wordpress-tenant.dbInstances" -}}
{{- $n := int (.Values.database.cluster.instances | default 1) -}}
{{- if (include "bp-wordpress-tenant.peerRuleBase" .) -}}
{{- max $n (min 3 (int (dig "topology" "haInstances" 3 (.Values.database | toJson | fromJson)))) -}}
{{- else -}}{{- $n -}}{{- end -}}
{{- end -}}
{{- define "bp-wordpress-tenant.peerRule" -}}
{{- if and (include "bp-wordpress-tenant.peerRuleBase" .) (ne (int (include "bp-wordpress-tenant.dbInstances" .)) 2) -}}true{{- end -}}
{{- end -}}
{{- define "bp-wordpress-tenant.peerStandby" -}}
{{- $mark := dig "topology" "peerStandby" false (.Values.database | toJson | fromJson) -}}
{{- if and (or $mark (ne (include "bp-wordpress-tenant.drPromotionMechanism" .) "continuum")) (include "bp-wordpress-tenant.peerRule" .) -}}true{{- end -}}
{{- end -}}

{{- define "bp-wordpress-tenant.validatePromotion" -}}
{{- $m := include "bp-wordpress-tenant.drPromotionMechanism" . -}}
{{- if eq $m "" -}}
{{- fail "database.topology.promotion.mechanism is REQUIRED for a multi-region openova.topology (#5623): this chart renders a cross-region CNPG standby, and an undeclared pair is one that silently never promotes on a region kill. Set it to \"continuum\" (ADR-0015 D8: the Continuum in every region commits the move) or \"manual\" (the sovereign-admin commits openova.topology.primary=<surviving region>)." -}}
{{- end -}}
{{- if eq $m "dr-promoter" -}}
{{- fail "database.topology.promotion.mechanism=\"dr-promoter\" is NOT DELIVERABLE by bp-wordpress-tenant (#5623): this chart ships no dr-promoter Deployment. Declaring it would assert a failover that cannot happen. Use \"continuum\" (ADR-0015 D8)." -}}
{{- end -}}
{{- if eq $m "continuum" -}}
{{- $cnpgNs := include "bp-wordpress-tenant.cnpgNamespace" . -}}
{{- if ne $cnpgNs .Release.Namespace -}}
{{- fail (printf "database.topology.promotion.mechanism=\"continuum\" needs the CNPG Cluster in the release namespace %q (database.cluster.namespace=%q): Continuum observes status.demotionToken / lastPromotionToken on the Cluster labelled app.kubernetes.io/instance=<release> in the HelmRelease's target namespace, and would wait forever on a Cluster it cannot see (ADR-0015 D8)." .Release.Namespace $cnpgNs) -}}
{{- end -}}
{{- else if ne $m "manual" -}}
{{- fail (printf "database.topology.promotion.mechanism=%q is not a recognised mechanism (#5623). Valid: continuum | manual." $m) -}}
{{- end -}}
{{- end -}}

{{/*
wp-cli image reference, with optional `global.imageRegistry` rewrite for
Sovereign Harbor proxy-cache. Mirrors `wordpressImage` so both runtime
and CLI images route through the same proxy. Returns
`{registry/}repository:tag@digest` (digest omitted when empty).

#4152 — host-qualified-repository skip (same rule as wordpressImage):
  honours a host-qualified `oidc.cliImage.repository` (first "/"-segment
  contains "." or ":") verbatim and does NOT prepend `global.imageRegistry`.
  The default cliImage is the bare dockerhub `wordpress` (cli-* tag), so the
  prefix behaviour is byte-identical to before; the skip only fires if an
  overlay points cliImage at a host-qualified path.
*/}}
{{- define "bp-wordpress-tenant.wpCliImage" -}}
{{- $reg := .Values.global.imageRegistry | default "" -}}
{{- $repo := .Values.oidc.cliImage.repository -}}
{{- $tag := .Values.oidc.cliImage.tag -}}
{{- $digest := .Values.oidc.cliImage.digest | default "" -}}
{{- $firstSeg := first (splitList "/" $repo) -}}
{{- $hostQualified := or (contains "." $firstSeg) (contains ":" $firstSeg) -}}
{{- $base := $repo -}}
{{- if and $reg (not $hostQualified) -}}
{{- $base = printf "%s/%s" $reg $repo -}}
{{- end -}}
{{- if $digest -}}
{{- printf "%s:%s@%s" $base $tag $digest -}}
{{- else -}}
{{- printf "%s:%s" $base $tag -}}
{{- end -}}
{{- end -}}

{{/*
Resolved OIDC issuer URL. Resolution precedence (G117.5 W3.D3 #2744):

  1. Operator-supplied `oidc.issuerURL` non-placeholder → use verbatim.
  2. `sovereign.fqdn` + `org.realm` populated (G117 per-Org realm
     topology) → derive `https://auth.<sovereign.fqdn>/realms/<org.realm>`.
  3. `sovereign.fqdn` + `smeSubdomain` populated (legacy SME-fleet
     topology) → derive `https://auth.<sovereign.fqdn>/realms/sme-<sub>`.
  4. `oidc.issuerURL` placeholder AND legacy `keycloak.realmURL` set →
     fold legacy alias.
  5. Fall back to whatever `oidc.issuerURL` is (the smoke-render
     placeholder) so `helm template` continues to render valid YAML.

The placeholder is `https://keycloak.org.local/realms/org`.
*/}}
{{- define "bp-wordpress-tenant.oidcIssuerURL" -}}
{{- $modern := .Values.oidc.issuerURL -}}
{{- $legacy := .Values.keycloak.realmURL -}}
{{- /* #4139: lockstep with the values.yaml oidc.issuerURL placeholder default.
       The #3985 SME→Organization rename moved the values.yaml default
       sme.local/realms/sme → org.local/realms/org but left this constant
       on the old string — so `ne $modern $placeholder` was ALWAYS true and
       the legacy keycloak.realmURL fold (case 4) became unreachable, failing
       chart test oidc-config.sh Case 2 + silently blocking every publish
       since 0.4.1 (only 0.4.0/0.4.1 are on ghcr; 0.4.2 never shipped). */}}
{{- $placeholder := "https://keycloak.org.local/realms/org" -}}
{{- $sovFQDN := .Values.sovereign.fqdn | default "" -}}
{{- $orgRealm := .Values.org.realm | default "" -}}
{{- $smeSub := .Values.smeSubdomain | default "" -}}
{{- $idIssuer := dig "openova" "identity" "issuerURL" "" (.Values | toJson | fromJson) -}}
{{- if ne $modern $placeholder -}}
{{- $modern -}}
{{- else if $idIssuer -}}
{{- $idIssuer -}}
{{- else if and $sovFQDN $orgRealm -}}
{{- printf "https://auth.%s/realms/%s" $sovFQDN $orgRealm -}}
{{- else if and $sovFQDN $smeSub -}}
{{- printf "https://auth.%s/realms/sme-%s" $sovFQDN $smeSub -}}
{{- else if $legacy -}}
{{- $legacy -}}
{{- else -}}
{{- $modern -}}
{{- end -}}
{{- end -}}

{{/*
G117.5 W3.D3: resolved Org realm name — fed into the AppRegistration
ConfigMap's `data.realm` field for bp-sso-bridge consumption.
Precedence: org.realm > smeSubdomain → `sme-<sub>` > "default".
*/}}
{{- define "bp-wordpress-tenant.orgRealm" -}}
{{- $idRealm := dig "openova" "identity" "realm" "" (.Values | toJson | fromJson) -}}
{{- if $idRealm -}}
{{- $idRealm -}}
{{- else if .Values.org.realm -}}
{{- .Values.org.realm -}}
{{- else if .Values.smeSubdomain -}}
{{- printf "sme-%s" .Values.smeSubdomain -}}
{{- else -}}
default
{{- end -}}
{{- end -}}

{{/*
Resolved OIDC clientId. Same fold pattern as oidcIssuerURL.
*/}}
{{- define "bp-wordpress-tenant.oidcClientId" -}}
{{- $modern := .Values.oidc.clientId -}}
{{- $legacy := .Values.keycloak.clientID -}}
{{- $app := dig "openova" "application" "name" "" (.Values | toJson | fromJson) -}}
{{- $appNS := dig "openova" "application" "namespace" "" (.Values | toJson | fromJson) -}}
{{- if and (eq $modern "wordpress") (include "bp-wordpress-tenant.ssoFromIdentity" .) $app -}}
{{- /* One client per instance: every WordPress in a realm registered the
       same `wordpress` client, so each install overwrote the previous
       one's redirect URIs (Refs #7067). */ -}}
{{- printf "%s-%s" ($appNS | default .Release.Namespace) $app -}}
{{- else if and (eq $modern "wordpress") $legacy -}}
{{- $legacy -}}
{{- else -}}
{{- $modern -}}
{{- end -}}
{{- end -}}

{{/*
Resolved OIDC clientSecretName. Same fold pattern as oidcIssuerURL.
*/}}
{{- define "bp-wordpress-tenant.oidcClientSecretName" -}}
{{- $modern := .Values.oidc.clientSecretName -}}
{{- $legacy := .Values.keycloak.clientSecretName -}}
{{- if and (eq $modern "wordpress-oidc-client-secret") (or (include "bp-wordpress-tenant.ssoFromIdentity" .) (include "bp-wordpress-tenant.ssoFromStore" .)) -}}
{{- /* Delivered per instance: by bp-sso-bridge (ExternalSecret off the
       AppRegistration), or by sso-client-secret.yaml from the store. */ -}}
{{- printf "%s-oidc" (include "bp-wordpress-tenant.fullname" .) -}}
{{- else if and (eq $modern "wordpress-oidc-client-secret") $legacy -}}
{{- $legacy -}}
{{- else -}}
{{- $modern -}}
{{- end -}}
{{- end -}}

{{/*
ADR-0015 D6 — media store (Refs #7067). Returns "s3" or "pvc" and FAILS the
render on the two shapes D6 forbids:
  - media.store=pvc under a multi-region openova.topology: uploads would live
    on a region-local PVC that nothing replicates, so a primary move strands
    them in the old region;
  - an S3 bucket whose name bp-seaweedfs does not replicate (only `replicated`
    and `replicated-<suffix>` are synced cross-region).
*/}}
{{- define "bp-wordpress-tenant.mediaStore" -}}
{{- $m := .Values.media | default dict -}}
{{- $store := $m.store | default "s3" | toString | trim -}}
{{- if not (has $store (list "s3" "pvc")) -}}
{{- fail (printf "media.store=%q is not supported (ADR-0015 D6). Valid: s3 (replicated SeaweedFS bucket, default) | pvc (legacy single-region wp-content PVC)." $store) -}}
{{- end -}}
{{- if and (eq $store "pvc") (eq (include "bp-wordpress-tenant.multiRegion" .) "true") -}}
{{- fail "media.store=pvc is REFUSED for a multi-region openova.topology (ADR-0015 D6): uploads would live on the region-local `wp-content` PVC, which nothing replicates — after a primary move the new primary serves posts whose media exist only in the old region. Use media.store=s3 (the default: the replicated SeaweedFS bucket)." -}}
{{- end -}}
{{- if eq $store "s3" -}}
{{- $bucket := dig "s3" "bucket" "" $m | toString | trim -}}
{{- if not (regexMatch "^replicated(-[a-z0-9][a-z0-9-]*)?$" $bucket) -}}
{{- fail (printf "media.s3.bucket=%q is not a cross-region replicated bucket (ADR-0015 D6): bp-seaweedfs syncs only `replicated` and `replicated-<suffix>` between regions, so any other bucket is a region-local volume again." $bucket) -}}
{{- end -}}
{{- end -}}
{{- $store -}}
{{- end -}}

{{/* Object-key prefix of this Application's media: `<ns>/<app>` — the Application identity, the same in every region (the release name carries a per-region suffix, so uploads written in A were invisible from B after a move; Refs #7067). */}}
{{- define "bp-wordpress-tenant.mediaKeyPrefix" -}}
{{- $p := dig "s3" "keyPrefix" "" (.Values.media | default dict) | toString | trim | trimPrefix "/" | trimSuffix "/" -}}
{{- $app := dig "openova" "application" "name" "" (.Values | toJson | fromJson) -}}
{{- if $p -}}{{ $p }}{{- else if $app -}}{{ printf "%s/%s" .Release.Namespace $app }}{{- else -}}{{ printf "%s/%s" .Release.Namespace (include "bp-wordpress-tenant.fullname" .) }}{{- end -}}
{{- end -}}

{{/* Name of the reflected SeaweedFS S3 credentials Secret. */}}
{{- define "bp-wordpress-tenant.mediaS3SecretName" -}}
{{- $n := dig "s3" "credentials" "secretName" "" (.Values.media | default dict) | toString | trim -}}
{{- if $n -}}{{ $n }}{{- else -}}{{ printf "%s-media-s3" (include "bp-wordpress-tenant.fullname" .) | trunc 63 | trimSuffix "-" }}{{- end -}}
{{- end -}}

{{/*
The path in the secret store of the website's own media key (bindings.media),
empty while the Application holds no such binding. The key opens the part
`<namespace>/<Application>/` of the bucket `replicated` and nothing else, so a
render that would look for the media anywhere else fails.
*/}}
{{- define "bp-wordpress-tenant.mediaBindingPath" -}}
{{- $b := get (.Values.bindings | default dict) "media" -}}
{{- if $b -}}
{{- if not (kindIs "map" $b) -}}{{- fail "bindings.media is not a map" -}}{{- end -}}
{{- $path := get $b "path" | toString -}}
{{- if not (regexMatch (printf "^mounted/data/%s/shared/binding-media/e[1-9][0-9]*$" .Release.Namespace) $path) -}}
{{- fail (printf "bindings.media: path %q is not mounted/data/%s/shared/binding-media/e<N>" $path .Release.Namespace) -}}
{{- end -}}
{{- $own := printf "%s/%s" .Release.Namespace (dig "openova" "application" "name" "" (.Values | toJson | fromJson)) -}}
{{- $prefix := include "bp-wordpress-tenant.mediaKeyPrefix" . -}}
{{- if or (ne $prefix $own) (ne (.Values.media.s3.bucket | toString) "replicated") -}}
{{- fail (printf "bindings.media opens replicated/%s, the media are at %s/%s; leave media.s3.bucket and media.s3.keyPrefix at their defaults and set openova.application.name" $own .Values.media.s3.bucket $prefix) -}}
{{- end -}}
{{- $path -}}
{{- end -}}
{{- end -}}

{{/* Name of the class that mounts the website's own media key. */}}
{{- define "bp-wordpress-tenant.mediaKeyClass" -}}
{{- printf "%s-media-key" (include "bp-wordpress-tenant.fullname" . | trunc 53 | trimSuffix "-") -}}
{{- end -}}

{{/*
What the volume media-s3 holds, the files access-key-id and secret-access-key:
the website's own key from the secret store, or the reflected Secret
(media-s3-secret.yaml) while the Application holds no binding.
*/}}
{{- define "bp-wordpress-tenant.mediaS3Source" -}}
{{- if include "bp-wordpress-tenant.mediaBindingPath" . -}}
csi:
  driver: secrets-store.csi.k8s.io
  readOnly: true
  volumeAttributes:
    secretProviderClass: {{ include "bp-wordpress-tenant.mediaKeyClass" . }}
{{- else -}}
secret:
  secretName: {{ include "bp-wordpress-tenant.mediaS3SecretName" . }}
  items:
    - key: {{ .Values.media.s3.credentials.accessKeyIdKey }}
      path: access-key-id
    - key: {{ .Values.media.s3.credentials.secretAccessKeyKey }}
      path: secret-access-key
{{- end -}}
{{- end -}}

{{/* Name of the LEGACY region-local wp-content PVC. */}}
{{- define "bp-wordpress-tenant.wpContentPvcName" -}}
{{- printf "%s-wp-content" (include "bp-wordpress-tenant.fullname" .) -}}
{{- end -}}

{{/* "true" when the wp-content volume is the legacy PVC. */}}
{{- define "bp-wordpress-tenant.wpContentOnPvc" -}}
{{- if and (eq (include "bp-wordpress-tenant.mediaStore" .) "pvc") .Values.persistence.wpContent.enabled -}}true{{- end -}}
{{- end -}}

{{/*
ADR-0015 D2 (Refs #7067) — "true" when the application-controller rendered
`openova.identity` (the realm the Organization's users sign in with). SSO is
then registered in that realm by bp-sso-bridge, which also DELIVERS the client
secret (ExternalSecret declared on the AppRegistration), so the chart neither
invents a realm nor generates a secret Keycloak never learns.
Not when the issuer is the Organization's own Keycloak (ssoFromOrgKeycloak):
the issuer, the client and its secret always come from one Keycloak.
*/}}
{{- define "bp-wordpress-tenant.ssoFromIdentity" -}}
{{- $r := dig "openova" "identity" "realm" "" (.Values | toJson | fromJson) -}}
{{- $i := dig "openova" "identity" "issuerURL" "" (.Values | toJson | fromJson) -}}
{{- if and $r $i (not (include "bp-wordpress-tenant.ssoFromOrgKeycloak" .)) -}}true{{- end -}}
{{- end -}}

{{/*
"true" when the issuer is the Keycloak the Organization controller gives this
Organization: https://keycloak.<slug>.<pool>/realms/org-<slug>, the namespace
being <slug> (core/controllers/organization/internal/gitops/org_tenant.go). Its
realm holds the client `wordpress` (platform/keycloak/chart/templates/
configmap-tenant-realm.yaml), so this chart uses that client and its secret.
*/}}
{{- define "bp-wordpress-tenant.ssoFromOrgKeycloak" -}}
{{- $issuer := include "bp-wordpress-tenant.oidcIssuerURL" . -}}
{{- $slug := .Release.Namespace -}}
{{- if and (hasPrefix (printf "https://keycloak.%s." $slug) $issuer) (hasSuffix (printf "/realms/org-%s" $slug) $issuer) -}}true{{- end -}}
{{- end -}}

{{/*
"true" when people sign in at the Organization's own realm (ADR-0069): the
Organization controller keeps the groups of that realm equal to the
Organization's record, so the claim `groups` decides who administers the site
(deployment.yaml, openova-role-from-groups). The Sovereign's realm carries an
idpHint, and an Organization's own Keycloak is ssoFromOrgKeycloak: neither
holds these groups, so there the admin-user Job names the administrator.
*/}}
{{- define "bp-wordpress-tenant.rolesFromIdentity" -}}
{{- if and .Values.oidc.enabled (include "bp-wordpress-tenant.ssoFromIdentity" .) (not (dig "openova" "identity" "idpHint" "" (.Values | toJson | fromJson))) -}}true{{- end -}}
{{- end -}}

{{/*
"true" when a multi-region release reads that client secret from its region's
store (sso-client-secret.yaml): the Organization's Keycloak runs in one region
and publishes the value to every region's store. A client secret Secret that
the operator names (oidc.clientSecretName) is used as it is.
*/}}
{{- define "bp-wordpress-tenant.ssoFromStore" -}}
{{- $default := "wordpress-oidc-client-secret" -}}
{{- if and (include "bp-wordpress-tenant.multiRegion" .) (include "bp-wordpress-tenant.ssoFromOrgKeycloak" .) (eq (.Values.oidc.clientSecretName | toString) $default) (has (.Values.keycloak.clientSecretName | default $default) (list $default)) -}}true{{- end -}}
{{- end -}}

{{/* The store key of that value: platform/keycloak/chart/templates/configmap-tenant-realm.yaml writes it. */}}
{{- define "bp-wordpress-tenant.ssoStoreKey" -}}
{{- printf "openova/apps/%s/oidc/%s" .Release.Namespace (include "bp-wordpress-tenant.oidcClientId" .) -}}
{{- end -}}

{{/*
#5480 (A16): what a multi-region release without the identity contract lacks.
sso-secret.yaml fails the render with it when the release holds no client
secret yet and the cluster can be read (it never mints one per region);
NOTES.txt prints it for a release installed before that rule, which keeps the
Secret each region minted.
*/}}
{{- define "bp-wordpress-tenant.ssoIdentityMissing" -}}
a multi-region WordPress takes its sign-on client secret from the identity contract, which this release lacks: set openova.identity.realm and openova.identity.issuerURL (the application controller sets both once the Organization's realm is Ready, and bp-sso-bridge then delivers one client secret to every region), or set oidc.issuerURL to the Organization's own Keycloak (the application controller sets it for every Organization that has one, and that Keycloak publishes one client secret to every region), or set oidc.enabled=false (#5480)
{{- end -}}

{{/*
#5480: "true" when the render can read the cluster, so a `lookup` that finds
nothing means the object is absent. An install or upgrade lists at least one
Node; `helm template` and a client-side dry run have no cluster, `lookup`
returns an empty map there and this is "". A Node list the release may not
read fails the render (helm returns every lookup error but NotFound). The
precedent is system-upgrade-controller.plansWanted (SOV-720): "Where the
cluster cannot be read (helm template), the Plans are rendered."
*/}}
{{- define "bp-wordpress-tenant.clusterReadable" -}}
{{- if dig "items" (list) (lookup "v1" "Node" "" "") -}}true{{- end -}}
{{- end -}}

{{/*
The kc_idp_hint the WordPress login appends: the realm's own broker when the
application-controller names one (openova.identity.idpHint), else ssoIdpHint.
*/}}
{{- define "bp-wordpress-tenant.ssoIdpHint" -}}
{{- dig "openova" "identity" "idpHint" (.Values.ssoIdpHint | default "") (.Values | toJson | fromJson) -}}
{{- end -}}

{{- /*
bp-wordpress-tenant.ownHost: the host of a route of this chart, checked: a host under
`console.` belongs to the console, a wildcard covers hosts that are not this
Application's alone, and a host is written as the Gateway API asks. The API and the
policy route-host-ownership say the same; who owns a host is theirs alone, a chart
does not know the zones.
Argument: dict host <host> value <the value that names it>.
*/ -}}
{{- define "bp-wordpress-tenant.ownHost" -}}
{{- $h := toString .host | trim | lower -}}
{{- if eq (first (splitList "." (trimPrefix "*." $h))) "console" -}}
{{- fail (printf "%s names %q: a host that begins with \"console.\" belongs to the console and only the platform serves pages there. Choose another first name." .value .host) -}}
{{- end -}}
{{- if hasPrefix "*" $h -}}
{{- fail (printf "%s names %q: a wildcard covers hosts that are not this Application's alone. Name the exact host." .value .host) -}}
{{- end -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" (toString .host)) -}}
{{- fail (printf "%s names %q: a host is written in lower case with letters, digits, dashes and dots, and without a dot at the end." .value .host) -}}
{{- end -}}
{{- .host -}}
{{- end -}}
