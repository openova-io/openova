{{- /*
The database engine of OpenBao across regions (SEC-291; spike SEC-280,
points 6 and 7, docs/ledger/plan/spikes/SEC-280.md). openova.dbBinder renders
it when its input carries regions with a peer, and of it the rotator alone for
the static entries of one region (SOV-664, _db-rotator.tpl).

regions: {name, self, primary, peers}
  name     the database's one name in every region (the pair's name, not the
           Cluster of one region), [a-z0-9-], at most 40 characters: it names
           the copies, the views, the status and the CronJobs
  self     this region's id; primary the region the topology names primary;
           peers the other regions; ids are DNS labels, primary is self or a
           peer, self is no peer, no id twice. The caller passes the single
           source the pair already has: openova.topology (platform/topology-lib)
           or the pair's own side and failover values.

The rule: a pod never reads another region's store and never needs to know
which region owns a role. Each static role has ONE rotating owner at a time:
the store of the region where the database is primary. Every region renders:
  ConfigMap <cluster>-openbao-db-roles, the binder's identity (as one region)
  Fake generator and PushSecret <name>-db-region-view: External Secrets writes
           this region's view, {primary: <its primary>}, at
           openova/apps/<ns>/db.regions/<name>/<self> of the kv mount secret,
           into its own store (openova.dbOwnStore) and into each peer's (vault-<peer>, the peer mount of decision record 0015): the
           existing push to the peer, not a second one
  Fake generator and PushSecret <name>-db-region-readers: since when every
           reader of this region takes the user name with the password, and
           which login this region's copy names (no password), at
           openova/apps/<ns>/db.regions/<name>/<self>/readers of every store;
           this region's rotator keeps the value, and the region that owns the
           roles changes a login only when every region reported one
  CronJob openbao-db-rotate-<hash> (static entries only), every 10 minutes,
           openova.dbRotatorScript (_db-rotator.tpl), as the binder's identity
Where self is primary it also renders:
  the binder Job (connection and dynamic roles; never a static role)
  per static entry a VaultDynamicSecret generator and a PushSecret
           <name>-db-copy-<hash of the OpenBao role>: every minute External
           Secrets reads db/static-creds/<role> of this region's store as the
           entry's service account and writes username and password at
           openova/apps/<ns>/db.static/<ns>/<serviceAccount>/<database> into
           this region's store and into every peer's
  CronJob openbao-db-reap-<hash> (dynamic entries only), hourly,
           openova.dbReaperScript below.
The pods of every region read the copy of their own region's store at that one
path (openova.dbCredentials); the owner region's pods too, so a switch changes
no pod's source. A dynamic user is issued and read in the primary region only.

The bound: from a change until a pod's mounted files show the new login, the
copy waits for the next refresh of the PushSecret (60 s) and the files for the
CSI driver's next poll (rotationPollInterval of platform/secrets-store-csi,
3600 s): 3660 s at worst while both writes succeed. In that time the pod logs in
with the former user name and password, which stay valid (two logins take
turns, SOV-664). So a consumer reads BOTH files, username and password; one
whose user name is fixed keeps the rotator from changing anything
(reader-fixed-login). A write that fails is retried by External Secrets and
shown in the PushSecret's Ready condition and in the rotator's status; the
rotator starts no change before both stores hold the current login.
*/ -}}

{{- /* openova.dbRegions: the regions input checked, as JSON:
{"multi": false} for one region, else {multi, name, self, primary, peers,
owner (self is primary), mark (6 hex of SHA-256 of self: the mark of the
users this region's store issues)}. Input: dict "in" (the binder's input),
"ns", "cluster". */ -}}
{{- define "openova.dbRegions" -}}
{{- $r := .in.regions | default dict -}}
{{- if not (kindIs "map" $r) }}{{ fail "openova.dbBinder: regions must be a map {name, self, primary, peers}" }}{{ end -}}
{{- $peers := $r.peers | default list -}}
{{- if not (kindIs "slice" $peers) }}{{ fail "openova.dbBinder: regions.peers must be a list of region ids" }}{{ end -}}
{{- if not $peers -}}
{"multi":false}
{{- else -}}
{{- $label := "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" -}}
{{- $name := toString ($r.name | default "") -}}
{{- if or (gt (len $name) 40) (not (regexMatch $label $name)) }}{{ fail (printf "openova.dbBinder: regions.name %q is not [a-z0-9-] of at most 40 characters: the database's one name in every region" $name) }}{{ end -}}
{{- $self := toString ($r.self | default "") -}}
{{- $primary := toString ($r.primary | default "") -}}
{{- $marks := dict -}}
{{- range concat (list $self) $peers -}}
{{- $id := toString . -}}
{{- if or (gt (len $id) 63) (not (regexMatch $label $id)) }}{{ fail (printf "openova.dbBinder: region id %q of regions is not a DNS label" $id) }}{{ end -}}
{{- $m := sha256sum $id | trunc 6 -}}
{{- if hasKey $marks $m }}{{ fail (printf "openova.dbBinder: regions %s and %s share the mark %s (or a region is listed twice): the reaper could not tell their users apart" (index $marks $m) $id $m) }}{{ end -}}
{{- $_ := set $marks $m $id -}}
{{- end -}}
{{- if not (or (eq $primary $self) (has $primary $peers)) }}{{ fail (printf "openova.dbBinder: regions.primary %q is neither self (%q) nor a peer %v" $primary $self $peers) }}{{ end -}}
{{- dict "multi" true "name" $name "self" $self "primary" $primary "peers" $peers "owner" (eq $self $primary) "mark" (sha256sum $self | trunc 6) | toJson -}}
{{- end -}}
{{- end -}}

{{- /* openova.dbOwnStore: the store of this region that a push of the library
names, as JSON {kind, name}. In a release of an Organization's Application
(openova.application.name, which application-controller sets) it is the
SecretStore openbao of the namespace, because vault-region1 serves no namespace
of an Organization (SEC-632); elsewhere it is the ClusterSecretStore
vault-region1. Input: the root context. */ -}}
{{- define "openova.dbOwnStore" -}}
{{- $app := (.Values.openova | default dict).application | default dict -}}
{{- if $app.name -}}
{"kind":"SecretStore","name":"openbao"}
{{- else -}}
{"kind":"ClusterSecretStore","name":"vault-region1"}
{{- end -}}
{{- end -}}

{{- /* openova.dbRegionsObjects: the objects across regions (see the head of
this file). Input: dict ctx, ns, cluster, rg (openova.dbRegions), sa (the
binder's ServiceAccount), roles (the binder's map of OpenBao role name to its
JSON entry), image, addr. */ -}}
{{- define "openova.dbRegionsObjects" -}}
{{- $ctx := .ctx -}}
{{- $ns := .ns -}}
{{- $rg := .rg -}}
{{- /* The name of the CronJobs and their scripts: one per database and namespace. */ -}}
{{- $base := sha256sum (printf "%s|%s" $ns $rg.name) | trunc 10 -}}
{{- $s := ($ctx.Values.openova | default dict).secrets | default dict -}}
{{- $static := list -}}
{{- $dynamic := false -}}
{{- range $n := keys .roles | sortAlpha -}}
{{- $e := index $.roles $n | fromJson -}}
{{- if hasKey $e "role" }}{{ $static = append $static (dict "n" $n "e" $e) }}{{ else }}{{ $dynamic = true }}{{ end -}}
{{- end -}}
{{- $stores := list (include "openova.dbOwnStore" $ctx | fromJson) -}}
{{- range $rg.peers }}{{ $stores = append $stores (dict "kind" "ClusterSecretStore" "name" (printf "vault-%s" .)) }}{{ end -}}
{{- $labels := dict "app.kubernetes.io/name" "openbao-db-regions" "secrets.openova.io/library" "secrets-lib" "secrets.openova.io/db-pair" $rg.name -}}
{{- if $static }}
{{- if $rg.multi }}
---
apiVersion: generators.external-secrets.io/v1alpha1
kind: Fake
metadata:
  name: {{ printf "%s-db-region-view" $rg.name }}
  namespace: {{ $ns | quote }}
  labels:
    {{- toYaml $labels | nindent 4 }}
spec:
  data:
    primary: {{ $rg.primary | quote }}
---
apiVersion: external-secrets.io/v1alpha1
kind: PushSecret
metadata:
  name: {{ printf "%s-db-region-view" $rg.name }}
  namespace: {{ $ns | quote }}
  labels:
    {{- toYaml $labels | nindent 4 }}
spec:
  refreshInterval: 1m
  updatePolicy: Replace
  deletionPolicy: None
  secretStoreRefs:
{{- range $stores }}
    - kind: {{ .kind }}
      name: {{ .name }}
{{- end }}
  selector:
    generatorRef:
      apiVersion: generators.external-secrets.io/v1alpha1
      kind: Fake
      name: {{ printf "%s-db-region-view" $rg.name }}
  data:
    - match:
        secretKey: primary
        remoteRef:
          remoteKey: {{ printf "openova/apps/%s/db.regions/%s/%s" $ns $rg.name $rg.self }}
          property: primary
---
# The rotator of this region keeps the value (a patch of this object): per
# static role the time since when every reader here takes the user name too,
# and the login this region's copy names.
apiVersion: generators.external-secrets.io/v1alpha1
kind: Fake
metadata:
  name: {{ printf "%s-db-region-readers" $rg.name }}
  namespace: {{ $ns | quote }}
  labels:
    {{- toYaml $labels | nindent 4 }}
  annotations:
    # A release with drift correction leaves the value alone. An upgrade puts
    # "0" back; the next run writes it again, and a change waits until then.
    helm.toolkit.fluxcd.io/driftDetection: disabled
spec:
  data:
    readers: "0"
---
apiVersion: external-secrets.io/v1alpha1
kind: PushSecret
metadata:
  name: {{ printf "%s-db-region-readers" $rg.name }}
  namespace: {{ $ns | quote }}
  labels:
    {{- toYaml $labels | nindent 4 }}
spec:
  refreshInterval: 1m
  updatePolicy: Replace
  deletionPolicy: None
  secretStoreRefs:
{{- range $stores }}
    - kind: {{ .kind }}
      name: {{ .name }}
{{- end }}
  selector:
    generatorRef:
      apiVersion: generators.external-secrets.io/v1alpha1
      kind: Fake
      name: {{ printf "%s-db-region-readers" $rg.name }}
  data:
    - match:
        secretKey: readers
        remoteRef:
          remoteKey: {{ printf "openova/apps/%s/db.regions/%s/%s/readers" $ns $rg.name $rg.self }}
          property: readers
{{- if $rg.owner }}
{{- range $static }}
{{- include "openova.dbCopyObjects" (dict "name" (include "openova.dbCopyName" (dict "cluster" $rg.name "n" .n)) "ns" $ns "n" .n "e" .e "addr" $.addr "trust" $.trust "labels" $labels "stores" $stores) }}
{{- end }}
{{- end }}
{{- end }}
{{- $word := toString (.passwordChange | default $s.dbPasswordChange | default "") }}
{{- if not (regexMatch "^[A-Za-z0-9._:-]{0,64}$" $word) }}{{ fail (printf "openova.dbBinder: the word for a change of the password, %q (openova.secrets.dbPasswordChange or the input passwordChange), is not a word of at most 64 letters, digits, dots, colons, dashes and underscores (a date, for example)" $word) }}{{ end }}
{{- $script := include "openova.dbRotatorScript" . }}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ printf "openbao-db-rotate-%s" $base }}
  namespace: {{ $ns | quote }}
  labels:
    {{- toYaml $labels | nindent 4 }}
data:
  rotate.sh: |
{{ $script | indent 4 }}
---
apiVersion: batch/v1
kind: CronJob
metadata:
  name: {{ printf "openbao-db-rotate-%s" $base }}
  namespace: {{ $ns | quote }}
  labels:
    {{- toYaml $labels | nindent 4 }}
spec:
  schedule: {{ $s.dbRotateSchedule | default "*/10 * * * *" | quote }}
  concurrencyPolicy: Forbid
  startingDeadlineSeconds: 300
  successfulJobsHistoryLimit: 1
  failedJobsHistoryLimit: 3
  jobTemplate:
    metadata:
      labels:
        # The Job a CronJob creates is judged by policy flux-managed too
        # (platform/kyverno-policies, baseline/10-flux-managed.yaml).
        app.kubernetes.io/managed-by: flux
    spec:
      backoffLimit: 0
      template:
        {{- include "openova.dbCronPod" (dict "in" . "run" "rotate" "script" (printf "openbao-db-rotate-%s" $base) "env" (list
            (dict "name" "BAO_ADDR" "value" .addr)
            (dict "name" "BAO_CACERT" "value" "/etc/openbao-listener/ca.crt")
            (dict "name" "BAO_K8S_AUTH_PATH" "value" "kubernetes")
            (dict "name" "BAO_ROLE" "value" "db-binder")
            (dict "name" "JWT_FILE" "value" "/var/run/secrets/openova-db-bind/jwt")
            (dict "name" "PAIR_NAME" "value" $rg.name)
            (dict "name" "SELF_REGION" "value" $rg.self)
            (dict "name" "PRIMARY_REGION" "value" $rg.primary)
            (dict "name" "PEER_REGIONS" "value" (join " " $rg.peers))
            (dict "name" "WAIT_REGIONS" "value" (join " " (.waits | default list)))
            (dict "name" "ROTATE_EVERY" "value" "2592000")
            (dict "name" "CHANGE_WORD" "value" $word)
            (dict "name" "STATUS_NAME" "value" (printf "%s-openbao-db-rotation" $rg.name))) "jwt" true) | nindent 8 }}
{{- end }}
{{- if and $rg.multi $rg.owner $dynamic }}
{{- $script := include "openova.dbReaperScript" . }}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ printf "openbao-db-reap-%s" $base }}
  namespace: {{ $ns | quote }}
  labels:
    {{- toYaml $labels | nindent 4 }}
data:
  reap.sh: |
{{ $script | indent 4 }}
---
apiVersion: batch/v1
kind: CronJob
metadata:
  name: {{ printf "openbao-db-reap-%s" $base }}
  namespace: {{ $ns | quote }}
  labels:
    {{- toYaml $labels | nindent 4 }}
spec:
  schedule: {{ $s.dbReapSchedule | default "41 * * * *" | quote }}
  concurrencyPolicy: Forbid
  startingDeadlineSeconds: 300
  successfulJobsHistoryLimit: 1
  failedJobsHistoryLimit: 3
  jobTemplate:
    metadata:
      labels:
        # The Job a CronJob creates is judged by policy flux-managed too
        # (platform/kyverno-policies, baseline/10-flux-managed.yaml).
        app.kubernetes.io/managed-by: flux
    spec:
      backoffLimit: 0
      template:
        {{- include "openova.dbCronPod" (dict "in" . "run" "reap" "script" (printf "openbao-db-reap-%s" $base) "env" (list (dict "name" "REGION_MARK" "value" $rg.mark)) "jwt" false) | nindent 8 }}
{{- end }}
{{- end -}}

{{- /* openova.dbCopyKey: the key of the copy of a static role's password in
the kv mount secret of every region's store, the contract the consumers read
(openova.dbCredentials): openova/apps/<database namespace>/db.static/
<consumer namespace>/<service account>/<database>. The consumer's namespace is
the database's unless the entry names another (SEC-292); policy workload of
bp-openbao lets a pod read the copies of its own namespace and service account
from any database namespace. Input: dict ns (the database's namespace), cns
(optional, the consumer's), sa, database. */ -}}
{{- define "openova.dbCopyKey" -}}
{{- printf "openova/apps/%s/db.static/%s/%s/%s" .ns (.cns | default .ns) .sa .database -}}
{{- end -}}

{{- /* openova.dbCopyName: the name of the two copy objects of one static
role, <cluster>-db-copy-<the first 10 hex digits of the role's sha256>, in
one region and in a region pair alike. Input: dict cluster, n (the role). */ -}}
{{- define "openova.dbCopyName" -}}
{{- printf "%s-db-copy-%s" .cluster (sha256sum .n | trunc 10) -}}
{{- end -}}

{{- /* openova.dbCopyPath (SEC-292): the path a consumer of another
namespace reads its static role at, the copy in its own region's store, in
one region too: secret/data/<openova.dbCopyKey>. For a chart that lists the
two files in a SecretProviderClass of its own (openova.dbCredentials renders
one with only them). Input: dict dbNamespace, namespace (the consumer's),
serviceAccount, database. */ -}}
{{- define "openova.dbCopyPath" -}}
{{- printf "secret/data/%s" (include "openova.dbCopyKey" (dict "ns" .dbNamespace "cns" .namespace "sa" .serviceAccount "database" .database)) -}}
{{- end -}}

{{- /* openova.dbCopyObjects: the copy of one static role, a
VaultDynamicSecret generator and a PushSecret of one name: every minute
External Secrets reads db/static-creds/<role> of this region's store as the
entry's service account and writes username and password at
openova.dbCopyKey into each store: both in ONE version (dataTo with a
remoteKey), so no reader ever sees the name of one login with the password of
the other (SOV-664). Input: dict name, ns, n (the OpenBao role),
e (its entry), addr, labels, stores. */ -}}
{{- define "openova.dbCopyObjects" -}}
{{- $key := include "openova.dbCopyKey" (dict "ns" .ns "cns" .e.namespace "sa" .e.serviceAccount "database" .e.database) }}
---
apiVersion: generators.external-secrets.io/v1alpha1
kind: VaultDynamicSecret
metadata:
  name: {{ .name }}
  namespace: {{ .ns | quote }}
  labels:
    {{- toYaml .labels | nindent 4 }}
spec:
  method: GET
  path: {{ printf "db/static-creds/%s" .n | quote }}
  resultType: Data
  provider:
    server: {{ .addr | quote }}
    caProvider:
      type: ConfigMap
      name: {{ .trust }}
      key: ca.crt
      namespace: {{ .ns | quote }}
    auth:
      kubernetes:
        mountPath: kubernetes
        role: workload
        serviceAccountRef:
          name: {{ .e.serviceAccount }}
          audiences: [openbao]
---
apiVersion: external-secrets.io/v1alpha1
kind: PushSecret
metadata:
  name: {{ .name }}
  namespace: {{ .ns | quote }}
  labels:
    {{- toYaml .labels | nindent 4 }}
spec:
  refreshInterval: 1m
  updatePolicy: Replace
  deletionPolicy: None
  secretStoreRefs:
{{- range .stores }}
    - kind: {{ .kind }}
      name: {{ .name }}
{{- end }}
  selector:
    generatorRef:
      apiVersion: generators.external-secrets.io/v1alpha1
      kind: VaultDynamicSecret
      name: {{ .name }}
  dataTo:
{{- range .stores }}
    - storeRef:
        kind: {{ .kind }}
        name: {{ .name }}
      remoteKey: {{ $key }}
      match:
        regexp: "^(username|password)$"
{{- end }}
{{- end -}}

{{- /* openova.dbCronPod: the pod of the rotator or the reaper: the binder's
identity, image and hardening, its script, the roles ConfigMap, an API token
and, for the rotator, a token of audience openbao. Input: dict in (the input
of openova.dbRegionsObjects), run (rotate or reap), script (its ConfigMap),
env (a list of name and value), jwt (bool). */ -}}
{{- define "openova.dbCronPod" -}}
metadata:
  labels:
    app.kubernetes.io/name: {{ printf "openbao-db-%s" .run }}
    secrets.openova.io/library: secrets-lib
spec:
  restartPolicy: Never
  serviceAccountName: {{ .in.sa }}
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    runAsUser: 65534
    runAsGroup: 65534
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: {{ .run }}
      image: {{ .in.image | quote }}
      imagePullPolicy: IfNotPresent
      command: ["/bin/sh"]
      args: [{{ printf "/etc/openbao-db-%s/script/%s.sh" .run .run | quote }}]
      env:
        {{- range .env }}
        - {name: {{ .name }}, value: {{ .value | quote }}}
        {{- end }}
        - {name: KUBE_API, value: "https://kubernetes.default.svc"}
        - {name: KUBE_DIR, value: /var/run/secrets/openova-db-bind-kube}
        - {name: DB_NAMESPACE, value: {{ .in.ns | quote }}}
        - {name: DB_CLUSTER, value: {{ .in.cluster | quote }}}
        - {name: ROLES_DIR, value: /etc/openbao-db-bind/roles}
        - {name: WORK_DIR, value: /work}
        - {name: HOME, value: /work}
        - {name: KUBECACHEDIR, value: /cache}
      resources:
        requests:
          cpu: "10m"
          memory: "32Mi"
        limits:
          cpu: "200m"
          memory: "256Mi"
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: [ALL]
      volumeMounts:
        - {name: script, mountPath: {{ printf "/etc/openbao-db-%s/script" .run }}, readOnly: true}
        - {name: roles, mountPath: /etc/openbao-db-bind/roles, readOnly: true}
        {{- if .jwt }}
        - {name: jwt, mountPath: /var/run/secrets/openova-db-bind, readOnly: true}
        {{- end }}
        - {name: kube, mountPath: /var/run/secrets/openova-db-bind-kube, readOnly: true}
        - {name: work, mountPath: /work}
        - {name: cache, mountPath: /cache}
        {{- if .jwt }}
        - {name: openbao-ca, mountPath: /etc/openbao-listener, readOnly: true}
        {{- end }}
  volumes:
    - name: script
      configMap:
        name: {{ .script }}
    - name: roles
      configMap:
        name: {{ printf "%s-openbao-db-roles" .in.cluster }}
    {{- if .jwt }}
    - name: jwt
      projected:
        sources:
          - serviceAccountToken:
              audience: openbao
              expirationSeconds: 600
              path: jwt
    {{- end }}
    - name: kube
      projected:
        sources:
          - serviceAccountToken:
              expirationSeconds: 3600
              path: token
          - configMap:
              name: kube-root-ca.crt
              items:
                - {key: ca.crt, path: ca.crt}
    - name: work
      emptyDir:
        medium: Memory
        sizeLimit: 8Mi
    - name: cache
      emptyDir:
        sizeLimit: 64Mi
    {{- if .jwt }}
    - name: openbao-ca
      configMap:
        name: {{ .in.trust }}
        items: [{key: ca.crt, path: ca.crt}]
    {{- end }}
{{- end -}}

{{- /*
openova.dbReaperScript — the users a former primary issued (spike SEC-280,
point 6: after a switch its store can neither renew nor revoke them). One run
per CronJob tick of the primary region: in the Cluster's primary instance, as
the superuser over the local socket (the binder's way in), it lists the roles
of the engine's name form across regions, dbe-<mark>-<20 of [a-z0-9]>-<unix
time>, and drops one only when all of these hold: its mark is not this
region's (so this store issued it not and holds no lease of it), its validity
has a definite end that has passed, and pg_shdepend holds nothing of it (it
owns no object and holds no grant). It ends the user's sessions first and
drops with DROP ROLE, never with CASCADE, REASSIGN or DROP OWNED, and checks
the three conditions again in the statement itself. Every role it keeps is
logged with the reason. A standby, or no primary instance, does nothing.
*/ -}}
{{- define "openova.dbReaperScript" -}}
#!/bin/sh
# openbao-db-reap (SEC-291): ends the users a former primary region issued.
set -eu
umask 077
say() { echo "openbao-db-reap: $*"; }
die() { echo "openbao-db-reap: FATAL: $*" >&2; exit 1; }
errors() { printf '%s\n' "$1" | grep -E '(ERROR|FATAL):' | grep -v -E '^ *LINE [0-9]' | head -n 3; }
NOW="$(date +%s)"
cat > "$WORK_DIR/kubeconfig" <<EOF
apiVersion: v1
kind: Config
clusters:
  - name: here
    cluster: {server: "$KUBE_API", certificate-authority: "$KUBE_DIR/ca.crt"}
users:
  - name: reaper
    user: {tokenFile: "$KUBE_DIR/token"}
contexts:
  - name: here
    context: {cluster: here, user: reaper, namespace: "$DB_NAMESPACE"}
current-context: here
EOF
export KUBECONFIG="$WORK_DIR/kubeconfig"
sql() {
  _p="$1"; _d="$2"; shift 2
  kubectl -n "$DB_NAMESPACE" exec -i "$_p" -c postgres -- psql -X -q -v ON_ERROR_STOP=1 -U postgres -d "$_d" "$@"
}
pod="$(kubectl -n "$DB_NAMESPACE" get pods -l "cnpg.io/cluster=$DB_CLUSTER,cnpg.io/instanceRole=primary" \
  --field-selector=status.phase=Running -o jsonpath='{.items[*].metadata.name}' 2>/dev/null)" || pod=""
pod="${pod%% *}"
[ -n "$pod" ] || { say "no running primary instance of Cluster $DB_CLUSTER: nothing to do"; exit 0; }
st="$(printf '%s\n' "SELECT CASE WHEN pg_catalog.pg_is_in_recovery() THEN 'standby' ELSE 'primary' END;" | sql "$pod" postgres -t -A 2>&1)" || die "psql in $pod failed: $(errors "$st")"
[ "$st" = primary ] || { say "$pod answers '$st': only the primary drops a user"; exit 0; }
q="SELECT r.rolname || '|' || CASE WHEN r.rolvaliduntil IS NULL OR r.rolvaliduntil = 'infinity' THEN '-' ELSE pg_catalog.floor(EXTRACT(epoch FROM r.rolvaliduntil))::bigint::text END
|| '|' || (SELECT pg_catalog.count(*) FROM pg_catalog.pg_shdepend d WHERE d.refclassid = 'pg_catalog.pg_authid'::pg_catalog.regclass AND d.refobjid = r.oid)
FROM pg_catalog.pg_roles r WHERE r.rolname LIKE 'dbe-%' ORDER BY 1;"
rows="$(printf '%s\n' "$q" | sql "$pod" postgres -t -A 2>&1)" || die "psql in $pod failed: $(errors "$rows")"
: > "$WORK_DIR/drop"
printf '%s\n' "$rows" > "$WORK_DIR/rows"
while IFS='|' read -r name until deps; do
  [ -n "$name" ] || continue
  if ! printf '%s\n' "$name" | grep -q -x -E 'dbe-[0-9a-f]{6}-[a-z0-9]{20}-[0-9]{10}'; then
    say "kept $name: not of the engine's name form"; continue
  fi
  mark="$(printf '%s' "$name" | cut -d- -f2)"
  if [ "$mark" = "$REGION_MARK" ]; then say "kept $name: this region's store issued it and holds its lease"; continue; fi
  case "$until" in ''|-|*[!0-9]*) say "kept $name: its validity has no end"; continue ;; esac
  if [ "$until" -gt "$NOW" ]; then say "kept $name: valid until $until"; continue; fi
  if [ "$deps" != 0 ]; then say "kept $name: it owns or holds $deps objects"; continue; fi
  printf '%s\n' "$name" >> "$WORK_DIR/drop"
done < "$WORK_DIR/rows"
BAD=0
while read -r name; do
  out="$(sql "$pod" postgres 2>&1 <<EOF
DO \$do\$ BEGIN
  IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles r WHERE r.rolname = '$name' AND r.rolvaliduntil < pg_catalog.now()
      AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_shdepend d WHERE d.refclassid = 'pg_catalog.pg_authid'::pg_catalog.regclass AND d.refobjid = r.oid)) THEN
    PERFORM pg_catalog.pg_terminate_backend(pid) FROM pg_catalog.pg_stat_activity WHERE usename = '$name';
    DROP ROLE "$name";
  END IF;
END \$do\$;
EOF
)" || { say "dropping $name failed: $(errors "$out")"; BAD=1; continue; }
  say "dropped $name: issued by another region's store, its validity passed and it owns nothing"
done < "$WORK_DIR/drop"
[ "$BAD" = 0 ] || die "a drop failed"
say "done"
{{- end -}}

{{- /*
openova.dbCredentials — a consumer of the engine: the SecretProviderClass
whose files username and password a pod mounts. Input: dict ctx, name (the
SecretProviderClass), serviceAccount (the pod's), database, mode (static, ro
or rw), regions (optional, as openova.dbBinder's). The database is in the
consumer's namespace (the release's).
  static, one region    db/static-creds/<ns>.<sa>.<database> (SEC-290)
  static, regions       the copy of this region's store, the same path in
                        every region (openova.dbCopyKey)
  ro or rw              db/creds/<ns>.<sa>.<database>.<mode>; across regions
                        only where this region is the primary: a standby
                        cannot issue a user (spike SEC-280, step 1), so a
                        consumer of another region is refused here.
dbNamespace (optional, SEC-292) is the database's namespace when it is not the
consumer's: the consumer reads the copy of its static role in its own region's
store (openova.dbCopyPath), in one region too, and only mode static is
accepted.
*/ -}}
{{- define "openova.dbCredentials" -}}
{{- $ctx := .ctx -}}
{{- $ns := $ctx.Release.Namespace -}}
{{- $s := ($ctx.Values.openova | default dict).secrets | default dict -}}
{{- $sa := toString (.serviceAccount | default "") -}}
{{- $db := toString (.database | default "") -}}
{{- $mode := toString (.mode | default "") -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $sa) }}{{ fail (printf "openova.dbCredentials: serviceAccount %q is not a service account name" $sa) }}{{ end -}}
{{- if not (regexMatch "^[a-z_][a-z0-9_]*$" $db) }}{{ fail (printf "openova.dbCredentials: database %q is not [a-z_][a-z0-9_]*" $db) }}{{ end -}}
{{- $dbns := toString (.dbNamespace | default $ns) -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $dbns) }}{{ fail (printf "openova.dbCredentials: dbNamespace %q is not a namespace name" $dbns) }}{{ end -}}
{{- $rg := include "openova.dbRegions" (dict "in" . "ns" $ns "cluster" "") | fromJson -}}
{{- $path := "" -}}
{{- if ne $dbns $ns -}}
{{- if ne $mode "static" }}{{ fail (printf "openova.dbCredentials: %s of namespace %s asks for mode %q of database %s of namespace %s: a consumer of another namespace reads only the copy of its static role (mode static)" $sa $ns $mode $db $dbns) }}{{ end -}}
{{- $path = include "openova.dbCopyPath" (dict "dbNamespace" $dbns "namespace" $ns "serviceAccount" $sa "database" $db) -}}
{{- else if eq $mode "static" -}}
{{- $path = ternary (printf "secret/data/%s" (include "openova.dbCopyKey" (dict "ns" $ns "sa" $sa "database" $db))) (printf "db/static-creds/%s.%s.%s" $ns $sa $db) $rg.multi -}}
{{- else if has $mode (list "ro" "rw") -}}
{{- if and $rg.multi (not $rg.owner) }}{{ fail (printf "openova.dbCredentials: %s asks for a dynamic user (%s) of database %s in region %s, but the database is primary in region %s: a standby cannot issue a user and its store cannot renew one, so a consumer outside the primary region reads the static role's copy (mode static)" $sa $mode $db $rg.self $rg.primary) }}{{ end -}}
{{- $path = printf "db/creds/%s.%s.%s.%s" $ns $sa $db $mode -}}
{{- else -}}
{{- fail (printf "openova.dbCredentials: mode %q of %s/%s is none of static, ro and rw" $mode $sa $db) -}}
{{- end }}
---
apiVersion: secrets-store.csi.x-k8s.io/v1
kind: SecretProviderClass
metadata:
  name: {{ .name }}
  namespace: {{ $ns | quote }}
  labels:
    secrets.openova.io/library: secrets-lib
spec:
  provider: openbao
  parameters:
    openbaoAddress: {{ $s.openbaoAddress | default (include "openova.openbao.address" $.ctx) | quote }}
    roleName: workload
    audience: openbao
    objects: |
      - objectName: username
        secretPath: {{ $path }}
        secretKey: username
      - objectName: password
        secretPath: {{ $path }}
        secretKey: password
{{- end -}}
