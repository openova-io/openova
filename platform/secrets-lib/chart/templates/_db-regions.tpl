{{- /*
The database engine of OpenBao across regions (SEC-291; spike SEC-280,
points 6 and 7, docs/ledger/plan/spikes/SEC-280.md). openova.dbBinder renders
it when its input carries regions with a peer.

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
  CronJob openbao-db-rotate-<hash> (static entries only), every 10 minutes,
           openova.dbRotatorScript below, as the binder's identity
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

The bound: from a rotation until a pod's mounted file shows the new password,
the copy waits for the next refresh of the PushSecret (60 s) and the file for
the CSI driver's next poll (rotationPollInterval of platform/secrets-store-csi,
3600 s): 3660 s at worst while both writes succeed. In that window a new login
with the old password is refused and an open connection stays; the consumer
fetches again when a login is refused (the rule of SEC-300). A write that
fails is retried by External Secrets and shown in the PushSecret's Ready
condition and in the rotator's status; the rotator starts no rotation before
both stores hold the current password.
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
{{- if $rg.owner }}
{{- range $static }}
{{- include "openova.dbCopyObjects" (dict "name" (include "openova.dbCopyName" (dict "cluster" $rg.name "n" .n)) "ns" $ns "n" .n "e" .e "addr" $.addr "trust" $.trust "labels" $labels "stores" $stores) }}
{{- end }}
{{- end }}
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
            (dict "name" "ROTATE_EVERY" "value" "2592000")
            (dict "name" "STATUS_NAME" "value" (printf "%s-openbao-db-rotation" $rg.name))) "jwt" true) | nindent 8 }}
{{- end }}
{{- if and $rg.owner $dynamic }}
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
openova.dbCopyKey into each store. Input: dict name, ns, n (the OpenBao role),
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
  data:
{{- range list "username" "password" }}
    - match:
        secretKey: {{ . }}
        remoteRef:
          remoteKey: {{ $key }}
          property: {{ . }}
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
openova.dbRotatorScript — the rotator of every region (one run per CronJob
tick, never a loop). It decides from what this region knows, in this order:
  1. this region's view (PRIMARY_REGION, rendered from the single source) is
     not itself: not-owner;
  2. a peer's view in this region's store (written there by that peer's
     PushSecret) is missing, or names another region than this one:
     regions-disagree, and neither region rotates. A static role this store
     holds stays, with its password: this is the state of every database from
     the upgrade that adds a region until that region's first view, and of a
     switch or an upgrade that reached one region only. To create a role again
     sets a new password, so a role removed here would lock every running
     workload out (SOV-653);
  3. else this region is the owner, for each static role:
     absent, the newest  settling: no take-over yet, so that the former
     view under 900 s    owner's rotator has deleted its static role and its
                         copy's PushSecret is gone (one writer of the copy);
     absent here         taken-over: it creates the static role, OpenBao sets
                         a new password at once (one rotation), and the
                         PushSecret then writes the two copies;
     the copies behind   copy-pending: the PushSecret is not Ready, or its last
                         successful refresh is not later than the last
                         rotation; no rotation before both stores hold it;
     due (720h)          rotated, through db/rotate-role;
     else                current.
Where this region's own topology names another primary (not-owner), and only
there, it deletes the static role from this region's store when it is there: a
static role left in a store would rotate again the moment that region's
database turns writable (a failed rotation stays queued in OpenBao).
OpenBao's own timer of a static role is ten years (87600h), so every rotation
is this script's. Each role's decision is one line of ConfigMap STATUS_NAME,
"<state> <unix time> <sentence>", which this script alone writes; a failed
call of OpenBao or the API makes the run exit 1 after the status is written.
Input of the template: none of its values is rendered into the text.
*/ -}}
{{- define "openova.dbRotatorScript" -}}
#!/bin/sh
# openbao-db-rotate (SEC-291): the one rotating owner of the static roles of a
# database across regions.
set -eu
umask 077
say() { echo "openbao-db-rotate: $*"; }
die() { echo "openbao-db-rotate: FATAL: $*" >&2; exit 1; }
last() { printf '%s\n' "$1" | tail -n 1; }
body() { printf '%s\n' "$1" | sed '$d'; }
req() {
  _m="$1"; _u="$2"; shift 2
  curl -sS --cacert "$BAO_CACERT" --max-time 20 --retry 3 --retry-connrefused -X "$_m" -w '\n%{http_code}' "$@" "$_u"
}
bao() {
  if [ $# -ge 3 ]; then req "$1" "$BAO_ADDR/v1/$2" -H "@$WORK_DIR/bao-auth" --data-binary "@$3"
  else req "$1" "$BAO_ADDR/v1/$2" -H "@$WORK_DIR/bao-auth"; fi
}
cleanup() {
  if [ -f "$WORK_DIR/bao-auth" ]; then
    curl -sS --cacert "$BAO_CACERT" --max-time 10 -H "@$WORK_DIR/bao-auth" -X POST "$BAO_ADDR/v1/auth/token/revoke-self" >/dev/null 2>&1 || true
  fi
  rm -f "$WORK_DIR/bao-auth"
}
trap cleanup EXIT
# epoch <time in RFC 3339, UTC>: its seconds since 1970, or nothing.
epoch() { printf '%s' "$1" | jq -R -r 'sub("\\.[0-9]+"; "") | sub("\\+00:00$"; "Z") | (try fromdateiso8601 catch empty) | tostring' 2>/dev/null || true; }
NOW="$(date +%s)"
CONN="$DB_NAMESPACE.$DB_CLUSTER"
KEEP=87600h
KEEP_SECONDS=315360000
# A take-over waits until the newest view naming this region is 900 s old:
# longer than a run of the former owner's rotator (every 600 s), which deletes
# its static role, and than the upgrade that removes its copy's PushSecret,
# so the two stores never hold two writers of the copy.
SETTLE=900
BAD=0
mkdir -p "$WORK_DIR/status"
# st <role> <state> <sentence>: one line of the status.
st() { printf '%s %s %s\n' "$2" "$NOW" "$3" > "$WORK_DIR/status/$1"; say "$1: $2: $3"; }
: > "$WORK_DIR/static"
for f in "$ROLES_DIR"/*; do
  [ -f "$f" ] || continue
  n="$(basename "$f")"
  case "$n" in "$DB_NAMESPACE".*) ;; *) die "role $n is not of namespace $DB_NAMESPACE" ;; esac
  if jq -e 'has("role")' "$f" >/dev/null; then
    jq -r --arg n "$n" '[$n, .role] | join(" ")' "$f" >> "$WORK_DIR/static"
  fi
done
[ -s "$WORK_DIR/static" ] || { say "no static role"; exit 0; }
cat > "$WORK_DIR/kubeconfig" <<EOF
apiVersion: v1
kind: Config
clusters:
  - name: here
    cluster: {server: "$KUBE_API", certificate-authority: "$KUBE_DIR/ca.crt"}
users:
  - name: rotator
    user: {tokenFile: "$KUBE_DIR/token"}
contexts:
  - name: here
    context: {cluster: here, user: rotator, namespace: "$DB_NAMESPACE"}
current-context: here
EOF
export KUBECONFIG="$WORK_DIR/kubeconfig"
[ -r "$JWT_FILE" ] || die "the service-account token $JWT_FILE is not mounted"
out="$(printf '{"role":"%s","jwt":"%s"}' "$BAO_ROLE" "$(cat "$JWT_FILE")" \
  | req POST "$BAO_ADDR/v1/auth/$BAO_K8S_AUTH_PATH/login" --data-binary @-)" || true
t="$(body "$out" | jq -r '.auth.client_token // empty' 2>/dev/null)" || t=""
[ -n "$t" ] || die "login as $BAO_ROLE on auth/$BAO_K8S_AUTH_PATH refused (HTTP $(last "$out"))"
printf 'X-Vault-Token: %s\n' "$t" > "$WORK_DIR/bao-auth"
t=""

# Which region owns the static roles: this region's view and each peer's.
OWNER=yes; STATE=""; WHY=""; SINCE=0
if [ "$PRIMARY_REGION" != "$SELF_REGION" ]; then
  OWNER=no; STATE=not-owner; WHY="the topology of region $SELF_REGION names $PRIMARY_REGION as primary"
else
  for p in $PEER_REGIONS; do
    o="$(bao GET "secret/data/openova/apps/$DB_NAMESPACE/db.regions/$PAIR_NAME/$p" < /dev/null)" || true
    case "$(last "$o")" in
      200) v="$(body "$o" | jq -r '.data.data.primary // empty' 2>/dev/null)" || v=""
           # When the view took its value: External Secrets writes a version only on a change.
           a="$(epoch "$(body "$o" | jq -r '.data.metadata.created_time // empty' 2>/dev/null)")"
           [ -n "$a" ] || a="$NOW"
           [ "$a" -le "$SINCE" ] || SINCE="$a" ;;
      404) v="" ;;
      *) die "reading the view of region $p failed (HTTP $(last "$o"))" ;;
    esac
    if [ -z "$v" ]; then
      OWNER=no; STATE=regions-disagree; WHY="region $p has written no view of the primary into this store, so neither region rotates"; break
    fi
    if [ "$v" != "$SELF_REGION" ]; then
      OWNER=no; STATE=regions-disagree; WHY="region $SELF_REGION names itself primary and region $p names $v, so neither region rotates"; break
    fi
  done
fi
say "region $SELF_REGION, primary $PRIMARY_REGION, peers $PEER_REGIONS: ${STATE:-owner}"

while read -r n role; do
  copy="$PAIR_NAME-db-copy-$(printf '%s' "$n" | sha256sum | cut -c1-10)"
  o="$(bao GET "db/static-roles/$n" < /dev/null)" || true
  case "$(last "$o")" in
    200) have=yes ;;
    404) have=no ;;
    *) st "$n" error "reading db/static-roles/$n failed (HTTP $(last "$o"))"; BAD=1; continue ;;
  esac
  if [ "$OWNER" = no ] && [ "$have" = no ]; then
    st "$n" "$STATE" "$WHY; this store holds no static role of it"
    continue
  fi
  if [ "$STATE" = not-owner ]; then
    d="$(bao DELETE "db/static-roles/$n" < /dev/null)" || true
    case "$(last "$d")" in
      200|204) st "$n" "$STATE" "$WHY; the static role is removed from this store, which rotates it no more" ;;
      *) st "$n" error "$WHY, but removing db/static-roles/$n failed (HTTP $(last "$d"))"; BAD=1 ;;
    esac
    continue
  fi
  jq -n --arg db "$CONN" --arg u "$role" --arg p "$KEEP" '{db_name: $db, username: $u, rotation_period: $p}' > "$WORK_DIR/role.json"
  if [ "$have" = no ] && [ $((NOW - SINCE)) -lt "$SETTLE" ]; then
    st "$n" settling "every region names $SELF_REGION primary since $SINCE; this region takes the role over at $((SINCE + SETTLE)) at the earliest, once the former owner's copy writer and static role are gone"
    continue
  fi
  if [ "$have" = no ]; then
    c="$(bao POST "db/static-roles/$n" "$WORK_DIR/role.json" < /dev/null)" || true
    case "$(last "$c")" in
      200|204) st "$n" taken-over "region $SELF_REGION takes the role over: OpenBao set a new password, which PushSecret $copy writes into the stores of $SELF_REGION and $PEER_REGIONS" ;;
      *) st "$n" error "taking db/static-roles/$n over failed (HTTP $(last "$c")): $(body "$c" | jq -r '(.errors // []) | join("; ")' 2>/dev/null | cut -c1-200)"; BAD=1 ;;
    esac
    continue
  fi
  # An existing role: this write sets the timer and leaves the password alone.
  if [ "$(body "$o" | jq -r '.data.rotation_period // empty' 2>/dev/null)" != "$KEEP_SECONDS" ]; then
    c="$(bao POST "db/static-roles/$n" "$WORK_DIR/role.json" < /dev/null)" || true
    case "$(last "$c")" in
      200|204) say "$n: OpenBao's own timer set to $KEEP" ;;
      *) st "$n" error "setting the timer of db/static-roles/$n failed (HTTP $(last "$c"))"; BAD=1; continue ;;
    esac
  fi
  if [ "$STATE" = regions-disagree ]; then
    st "$n" "$STATE" "$WHY; the static role stays in this store and its password is unchanged"
    continue
  fi
  L="$(epoch "$(body "$o" | jq -r '.data.last_vault_rotation // empty' 2>/dev/null)")"
  ps="$(kubectl -n "$DB_NAMESPACE" get pushsecret "$copy" -o json < /dev/null 2>/dev/null)" || ps="{}"
  ready="$(printf '%s' "$ps" | jq -r '[.status.conditions[]? | select(.type == "Ready")][0].status // "Unknown"' 2>/dev/null)" || ready=Unknown
  msg="$(printf '%s' "$ps" | jq -r '[.status.conditions[]? | select(.type == "Ready")][0].message // "no status yet"' 2>/dev/null | cut -c1-200)" || msg="no status yet"
  R="$(epoch "$(printf '%s' "$ps" | jq -r '.status.refreshTime // empty' 2>/dev/null)")"
  if [ -z "$L" ]; then
    st "$n" error "OpenBao names no time of the last rotation of db/static-roles/$n"; BAD=1
  elif [ "$ready" != True ] || [ -z "$R" ] || [ "$R" -le "$L" ]; then
    st "$n" copy-pending "the stores of $SELF_REGION and $PEER_REGIONS do not show the password set at $L yet (PushSecret $copy, Ready $ready: $msg); no rotation before they do"
  elif [ $((NOW - L)) -ge "$ROTATE_EVERY" ]; then
    r="$(bao POST "db/rotate-role/$n" < /dev/null)" || true
    case "$(last "$r")" in
      200|204) st "$n" rotated "OpenBao set a new password, which PushSecret $copy writes into the stores of $SELF_REGION and $PEER_REGIONS" ;;
      *) st "$n" error "rotating db/rotate-role/$n failed (HTTP $(last "$r"))"; BAD=1 ;;
    esac
  else
    st "$n" current "both stores hold the password set at $L; the next rotation is due at $((L + ROTATE_EVERY))"
  fi
done < "$WORK_DIR/static"

jq -n --arg n "$STATUS_NAME" --arg ns "$DB_NAMESPACE" \
  '{apiVersion: "v1", kind: "ConfigMap", metadata: {name: $n, namespace: $ns, labels: {"app.kubernetes.io/name": "openbao-db-rotate", "secrets.openova.io/library": "secrets-lib"}}, data: {}}' > "$WORK_DIR/status.json"
for f in "$WORK_DIR/status"/*; do
  [ -f "$f" ] || continue
  jq --arg k "$(basename "$f")" --rawfile v "$f" '.data[$k] = ($v | rtrimstr("\n"))' "$WORK_DIR/status.json" > "$WORK_DIR/status.next"
  mv "$WORK_DIR/status.next" "$WORK_DIR/status.json"
done
kubectl apply --server-side --field-manager=openbao-db-rotate -f "$WORK_DIR/status.json" < /dev/null > /dev/null || die "writing ConfigMap $STATUS_NAME failed"
[ "$BAD" = 0 ] || die "a call failed; the status names it"
say "done"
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
