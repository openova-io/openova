#!/usr/bin/env bash
# bp-postgres — the retire gate of the owner logins (SEC-292,
# templates/retire-gate.yaml), as kit slot 16c installs it (release
# bp-postgres-shared-retire).
#
#   G1  the gate flag on: the objects of the gate and the marker, and nothing
#       else; the flag off (the kit's default): nothing renders.
#   G2  the gate reads each consumer workload by name only (a Role per
#       consumer namespace with resourceNames), the marker by name only, in
#       its own namespace the Clusters, the pods and psql in a pod alone, no
#       Secret anywhere, and binds the Roles to its own ServiceAccount.
#   G3  the consumers the gate checks, the hooks (deleted once they have all
#       succeeded, so no access outlives the check), and the marker: kept when
#       the release goes, watched by helm-controller, values
#       rolePasswords.retired.
#   G4  refused, each with its sentence: a marker without name, no consumer, a
#       consumer without static or of another kind, a value that is not a name.
#   G5  gate.sh against a stub kubectl, one row per state: it passes only when
#       every consumer has rolled out on its static role (no old pod left, every
#       pod available) without a required reference to an old Secret and no
#       owner session is open on a primary. The fixtures hold what each chart
#       renders: Grafana's pod template names ConfigMap grafana-database-settings
#       whether its static login is on or not, so only the annotation counts.
#       The namespaces of the two consumers of a ring a sovereign-admin may switch
#       off carry no ring label, so the gate's Role there still applies. The
#       stub's psql answers only the gate's owner-session query: the session's
#       user by usesysid, an owner by datdba, client backends, no superuser;
#       four rows each drop one of them from the gate and must fail; it
#       answers that query word for word only, so a fifth row that adds a
#       false condition must fail too.
#   G6  the window: the Secrets the retirement removes from a consumer
#       namespace (slots 16a, 16c and 16d, rolePasswords.retired false, then
#       true) are exactly the Secrets the gate checks for that namespace.
#   G7  the users that are left (SEC-645): every namespace a copy goes to is
#       one whose workloads the gate names, or one without a user (powerdns,
#       catalyst-system), and no file of the kit or of a chart outside slots
#       16* names that copy. The Organization services, on the shared instance
#       by the substitutes of slot 13 alone, are named: with their own Cluster
#       (the default) they are skipped, with the host set or the own Cluster
#       off the gate checks all four and fails on each. One of them is a
#       CronJob (billing's daily delete, BSS-639): read by name in batch, its
#       Job template judged as a pod template, no Job of it running.
#
# Usage: bash tests/retire-gate.sh [CHART_DIR] (after the chart's dependencies
# are built). Needs: helm, yq v4, jq. No cluster.
export KUBECONFIG=/dev/null LC_ALL=C
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "$chart_dir/../../.." && pwd)"
kit="$repo/clusters/_template/bootstrap-kit"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
G=shared-pg-retire-gate
G0=$G
FLAG='${SOVEREIGN_ENABLE_SHARED_PG:=false}'

# kitvalues <slot file> <release> <flag value>: the release's values, the
# defaults of the kit's ${VAR:=default} and ${VAR:-default} put in.
kitvalues() {
  N="$2" yq e 'select(.kind == "HelmRelease" and .metadata.name == strenv(N)) | .spec.values' "$kit/$1" \
    | sed "s/\${SOVEREIGN_ENABLE_SHARED_PG:=false}/$3/g; s/\${[A-Z_0-9]*:[=-]\([^}]*\)}/\1/g"
}
render() { # render <out> <release> <helm args...>
  local out="$1" rel="$2"; shift 2
  helm template "$rel" "$chart_dir" --namespace shared-data --api-versions postgresql.cnpg.io/v1 "$@" > "$out" 2> "$out.err"
}
ids() { yq ea '[select(.kind != null) | .kind + " " + .metadata.namespace + "/" + .metadata.name] | .[]' "$1" | sort; }
doc() { K="$2" NS="$3" N="$4" yq e "select(.kind == strenv(K) and .metadata.namespace == strenv(NS) and .metadata.name == strenv(N))" "$1" | yq e -o=json -I=0 "$5" -; }

[ "$(yq e 'select(.metadata.name == "bp-postgres-shared-retire") | .spec.values.retireGate.enabled' "$kit/16c-bp-postgres-shared-b.yaml")" = "$FLAG" ] \
  || fail "slot 16c does not gate the release on $FLAG"
kitvalues 16c-bp-postgres-shared-b.yaml bp-postgres-shared-retire true > "$tmp/on.yaml"
kitvalues 16c-bp-postgres-shared-b.yaml bp-postgres-shared-retire false > "$tmp/off.yaml"

echo "[bp-postgres] G1: the objects"
render "$tmp/r.yaml" shared-pg-retire -f "$tmp/on.yaml" || { cat "$tmp/r.yaml.err"; fail "the gate does not render"; }
want="ConfigMap flux-system/bp-postgres-shared-retired
ConfigMap shared-data/$G
Job shared-data/$G
Role flux-system/$G
Role grafana/$G
Role harbor/$G
Role keycloak/$G
Role powerdns-admin/$G
Role shared-data/$G
RoleBinding flux-system/$G
RoleBinding grafana/$G
RoleBinding harbor/$G
RoleBinding keycloak/$G
RoleBinding powerdns-admin/$G
RoleBinding shared-data/$G
ServiceAccount shared-data/$G"
got="$(ids "$tmp/r.yaml")"
[ "$got" = "$want" ] && pass "the gate renders its 16 objects and nothing else" \
  || fail "the gate renders: $(printf '%s' "$got" | tr '\n' ';')"
render "$tmp/off.out" shared-pg-retire -f "$tmp/off.yaml" || fail "the gate does not render with the flag off"
n="$(grep -c '^kind:' "$tmp/off.out" || true)"
[ "$n" = 0 ] && pass "the flag off renders nothing" || fail "the flag off renders $n objects"

echo "[bp-postgres] G2: read by name"
for row in 'keycloak statefulsets keycloak' 'harbor deployments harbor-core' 'grafana deployments grafana' 'powerdns-admin deployments powerdns-admin-bp-powerdns-admin'; do
  set -- $row
  r="$(doc "$tmp/r.yaml" Role "$1" "$G" .rules)"
  w="[{\"apiGroups\":[\"apps\"],\"resourceNames\":[\"$3\"],\"resources\":[\"$2\"],\"verbs\":[\"get\"]}]"
  [ "$r" = "$w" ] && pass "Role $1/$G gets $2 $3 alone" || fail "Role $1/$G rules are $r, not $w"
done
r="$(doc "$tmp/r.yaml" Role flux-system "$G" .rules)"
[ "$r" = '[{"apiGroups":[""],"resources":["configmaps"],"resourceNames":["bp-postgres-shared-retired"],"verbs":["get"]}]' ] \
  && pass "Role flux-system/$G gets the marker alone" || fail "Role flux-system/$G rules are $r"
r="$(doc "$tmp/r.yaml" Role shared-data "$G" .rules)"
[ "$r" = '[{"apiGroups":["postgresql.cnpg.io"],"resources":["clusters"],"verbs":["list"]},{"apiGroups":[""],"resources":["pods"],"verbs":["get","list"]},{"apiGroups":[""],"resources":["pods/exec"],"verbs":["get","create"]}]' ] \
  && pass "Role shared-data/$G lists the Clusters, gets the pods and runs psql in one, nothing else" || fail "Role shared-data/$G rules are $r"
n="$(yq ea '[select(.kind == "Role") | .rules[] | select(.resources[] | test("secret"))] | length' "$tmp/r.yaml")"
[ "$n" = 0 ] && pass "no Role of the gate reads a Secret" || fail "$n rules of the gate's Roles name Secrets"
for ns in shared-data flux-system grafana harbor keycloak powerdns-admin; do
  s="$(doc "$tmp/r.yaml" RoleBinding "$ns" "$G" '[.roleRef.name, .subjects]')"
  [ "$s" = "[\"$G\",[{\"kind\":\"ServiceAccount\",\"name\":\"$G\",\"namespace\":\"shared-data\"}]]" ] \
    && pass "RoleBinding $ns/$G binds its Role to ServiceAccount shared-data/$G" || fail "RoleBinding $ns/$G is $s"
done
sa="$(doc "$tmp/r.yaml" Job shared-data "$G" .spec.template.spec.serviceAccountName)"
[ "$sa" = "\"$G\"" ] && pass "the Job runs as ServiceAccount $G" || fail "the Job runs as $sa"

echo "[bp-postgres] G3: consumers, hooks, marker"
want='keycloak statefulsets keycloak keycloak-database-secret keycloak_app
harbor deployments harbor-core harbor-database-secret harbor_app
grafana deployments grafana grafana-database-env grafana_app
powerdns-admin deployments powerdns-admin-bp-powerdns-admin pda-shared-database-secret pda_app'
K=ConfigMap N="$G" yq e -N 'select(.kind == strenv(K) and .metadata.name == strenv(N)) | .data.consumers' "$tmp/r.yaml" > "$tmp/consumers"
K=ConfigMap N="$G" yq e -N 'select(.kind == strenv(K) and .metadata.name == strenv(N)) | .data["gate.sh"]' "$tmp/r.yaml" > "$tmp/gate.sh"
[ "$(cat "$tmp/consumers")" = "$want" ] && pass "the gate checks Keycloak, Harbor, Grafana and PowerDNS-Admin, each with its old Secret and static login" \
  || fail "the gate checks: $(tr '\n' ';' < "$tmp/consumers")"
for k in ServiceAccount Role RoleBinding ConfigMap Job; do
  h="$(yq ea "[select(.kind == \"$k\" and .metadata.name == \"$G\") | .metadata.annotations[\"helm.sh/hook\"] + \" \" + .metadata.annotations[\"helm.sh/hook-delete-policy\"]] | unique | .[]" "$tmp/r.yaml")"
  [ "$h" = "pre-install,pre-upgrade before-hook-creation,hook-succeeded" ] \
    && pass "$k $G: hook pre-install,pre-upgrade, deleted once it has succeeded" || fail "$k $G: hook and delete policy '$h'"
done
m="$(doc "$tmp/r.yaml" ConfigMap flux-system bp-postgres-shared-retired '[.metadata.annotations["helm.sh/hook"], .metadata.annotations["helm.sh/resource-policy"], .metadata.labels["reconcile.fluxcd.io/watch"]]')"
[ "$m" = '[null,"keep","Enabled"]' ] && pass "the marker is no hook, kept, watched" || fail "the marker hook, policy, watch: $m"
v="$(doc "$tmp/r.yaml" ConfigMap flux-system bp-postgres-shared-retired '.data["values.yaml"]' | jq -r . | yq e -o=json -I=0 .)"
[ "$v" = '{"rolePasswords":{"retired":true}}' ] && pass "the marker's values.yaml: rolePasswords.retired true" || fail "the marker's values.yaml: $v"

echo "[bp-postgres] G4: refusals"
refuse() { # refuse <label> <sentence> <values yaml>
  printf '%s\n' "$3" > "$tmp/bad.yaml"
  if render "$tmp/bad.out" shared-pg-retire -f "$tmp/on.yaml" -f "$tmp/bad.yaml"; then
    fail "$1: rendered"
  elif grep -qF "$2" "$tmp/bad.out.err"; then pass "$1: refused ($2)"
  else fail "$1: refused without '$2': $(tail -1 "$tmp/bad.out.err")"; fi
}
refuse "a marker without name" "retireGate.marker needs name and namespace" 'retireGate: {marker: {name: ""}}'
refuse "a marker without namespace" "retireGate.marker needs name and namespace" 'retireGate: {marker: {namespace: ""}}'
refuse "no consumer" "retireGate.consumers is empty" 'retireGate: {consumers: []}'
refuse "a consumer without static" "retireGate.consumers[0] needs namespace, name, secrets, static and kind" \
  'retireGate: {consumers: [{namespace: a, kind: Deployment, name: b, secrets: [c]}]}'
refuse "a consumer without secrets" "retireGate.consumers[0] needs namespace, name, secrets, static and kind" \
  'retireGate: {consumers: [{namespace: a, kind: Deployment, name: b, static: d}]}'
refuse "a DaemonSet" "retireGate.consumers[0] needs namespace, name, secrets, static and kind" \
  'retireGate: {consumers: [{namespace: a, kind: DaemonSet, name: b, secrets: [c], static: d}]}'
refuse "a Secret name with a blank" 'holds "c d", which is not a name' \
  'retireGate: {consumers: [{namespace: a, kind: Deployment, name: b, secrets: ["c d"], static: e}]}'
refuse "a static with a quote" "which is not a name" \
  'retireGate: {consumers: [{namespace: a, kind: Deployment, name: b, secrets: [c], static: "e'"'"'f"}]}'

echo "[bp-postgres] G5: gate.sh"
if [ ! -s "$tmp/gate.sh" ] || [ ! -s "$tmp/consumers" ]; then
  fail "the render holds no gate script or no consumers: the gate cannot run"
  echo "[bp-postgres] retire-gate: FAILED"; exit 1
fi
mkdir -p "$tmp/bin" "$tmp/kube"
: > "$tmp/kube/token"
cat > "$tmp/bin/kubectl" <<'EOF'
#!/bin/sh
# A stub of kubectl over the fixtures of $FIX: never a cluster.
ns=""; while [ "$1" = -n ]; do ns="$2"; shift 2; done
verb="$1"; shift
case "$verb" in
  get)
    what="$1"; name="${2:-}"
    case "$what" in
      configmap) [ -f "$FIX/marker" ] && { echo "configmap/$name"; exit 0; }; echo "Error from server (NotFound): configmaps \"$name\" not found" >&2; exit 1 ;;
      clusters.postgresql.cnpg.io) [ -f "$FIX/clusters.err" ] && { cat "$FIX/clusters.err"; exit 1; }; cat "$FIX/clusters"; exit 0 ;;
      pods) # get pods -l cnpg.io/cluster=<c>,cnpg.io/instanceRole=primary --field-selector=status.phase=Running
        c="${3#cnpg.io/cluster=}"; c="${c%%,*}"
        [ "$2 $3 $4" = "-l cnpg.io/cluster=$c,cnpg.io/instanceRole=primary --field-selector=status.phase=Running" ] || exit 9
        [ -f "$FIX/primary.$c" ] && cat "$FIX/primary.$c"; exit 0 ;;
    esac
    f="$FIX/$ns.$what.$name"
    [ -f "$f.json" ] && { cat "$f.json"; exit 0; }
    [ -f "$f.err" ] && { cat "$f.err"; exit 1; }
    echo "Error from server (NotFound): $what.apps \"$name\" not found"; exit 1 ;;
  exec) # psql reads the gate's query on stdin; anything else is refused
    pod="$2"; q="$(cat)"
    for p in "JOIN pg_catalog.pg_roles r ON r.oid = a.usesysid" "WHERE a.backend_type = 'client backend'" "AND r.rolname <> 'postgres'" "EXISTS (SELECT 1 FROM pg_catalog.pg_database d WHERE d.datdba = r.oid)"; do
      case "$q" in *"$p"*) ;; *) echo "not the gate's owner-session query, no \"$p\""; exit 7 ;; esac
    done
    [ "$q" = "$(cat "$FIX/../query")" ] || { echo "not the gate's owner-session query word for word"; exit 7; }
    [ -f "$FIX/psql.$pod.err" ] && { cat "$FIX/psql.$pod.err"; exit 1; }
    [ -f "$FIX/psql.$pod" ] && cat "$FIX/psql.$pod"; exit 0 ;;
esac
exit 9
EOF
chmod +x "$tmp/bin/kubectl"
# The gate's owner-session query, word for word.
cat > "$tmp/query" <<'EOF'
SELECT r.rolname || ':' || count(*) FROM pg_catalog.pg_stat_activity a JOIN pg_catalog.pg_roles r ON r.oid = a.usesysid
WHERE a.backend_type = 'client backend' AND r.rolname <> 'postgres'
AND EXISTS (SELECT 1 FROM pg_catalog.pg_database d WHERE d.datdba = r.oid) GROUP BY r.rolname ORDER BY 1;
EOF
cp "$tmp/gate.sh" "$tmp/gate.rendered"
base() { # the fixtures of a region where everything is ready, the gate as rendered
  rm -rf "$tmp/fix"; mkdir -p "$tmp/fix"; cp "$tmp/gate.rendered" "$tmp/gate.sh"
  while read -r cns kind name _ static; do
    jq -n --arg s "$static" --arg k "$kind" --arg c "$cns" '{metadata: {generation: 4}, spec: {replicas: 2, template: {metadata: {annotations: {"secrets.openova.io/db-login": $s}}, spec: {containers: [{name: "c", env: [{name: "A", valueFrom: {secretKeyRef: {name: "another", key: "k"}}}], envFrom: [{secretRef: {name: "another"}}]}], volumes: [{name: "v", secret: {secretName: "another"}}, {name: "p", projected: {sources: [{secret: {name: "another"}}]}}]}}}, status: {observedGeneration: 4, replicas: 2, updatedReplicas: 2, readyReplicas: 2, availableReplicas: 2}} | if $k == "statefulsets" then .status.currentRevision = "r-1" | .status.updateRevision = "r-1" else . end | if $c == "grafana" then .spec.template.spec.containers[0].envFrom += [{configMapRef: {name: "grafana-database-settings", optional: false}}] else . end' > "$tmp/fix/$cns.$kind.$name.json"
    # A CronJob: the same pod template inside its Job template, no rollout.
    [ "$kind" != cronjobs ] || edit "$tmp/fix/$cns.$kind.$name.json" '{metadata, spec: {jobTemplate: {spec: {template: .spec.template}}}, status: {lastScheduleTime: "2030-01-01T02:23:00Z"}}'
  done < "$tmp/consumers"
  echo "shared-pg shared-pg-b shared-pg-c" > "$tmp/fix/clusters"
  for c in shared-pg shared-pg-b shared-pg-c; do echo "$c-1" > "$tmp/fix/primary.$c"; : > "$tmp/fix/psql.$c-1"; done
}
H="$tmp/fix/harbor.deployments.harbor-core.json"
K8="$tmp/fix/keycloak.statefulsets.keycloak.json"
edit() { jq "$2" "$1" > "$1.new" && mv "$1.new" "$1"; }
row() { # row <label> <want rc> <sentence> <setup...>
  local label="$1" want="$2" say="$3"; shift 3
  base; "$@"
  rc=0
  FIX="$tmp/fix" PATH="$tmp/bin:$PATH" KUBE_API=https://127.0.0.1:1 KUBE_DIR="$tmp/kube" WORK_DIR="$tmp/work" \
    DB_NAMESPACE=shared-data MARKER_NAMESPACE=flux-system MARKER_NAME=bp-postgres-shared-retired \
    CONSUMERS="$tmp/consumers" sh "$tmp/gate.sh" > "$tmp/gate.out" 2>&1 || rc=$?
  if [ "$rc" = "$want" ] && grep -qF -- "$say" "$tmp/gate.out"; then pass "$label: exit $rc, '$say'"
  else fail "$label: exit $rc (want $want), output: $(tr '\n' ';' < "$tmp/gate.out")"; fi
}
nothing() { :; }
row "the marker exists" 0 "the owner logins are retired already" touch "$tmp/fix/marker"
row "all ready" 0 "every consumer runs on its static role: the owner logins retire" nothing
row "a required secretKeyRef" 1 "deployments harbor/harbor-core still requires Secret harbor-database-secret" \
  edit "$H" '.spec.template.spec.containers[0].env += [{name: "P", valueFrom: {secretKeyRef: {name: "harbor-database-secret", key: "password"}}}]'
row "a required envFrom" 1 "still requires Secret harbor-database-secret" \
  edit "$H" '.spec.template.spec.containers[0].envFrom += [{secretRef: {name: "harbor-database-secret"}}]'
row "a secret volume" 1 "still requires Secret harbor-database-secret" \
  edit "$H" '.spec.template.spec.volumes += [{name: "d", secret: {secretName: "harbor-database-secret"}}]'
row "a projected secret" 1 "still requires Secret harbor-database-secret" \
  edit "$H" '.spec.template.spec.volumes += [{name: "d", projected: {sources: [{secret: {name: "harbor-database-secret"}}]}}]'
row "an init container's secretKeyRef" 1 "still requires Secret harbor-database-secret" \
  edit "$H" '.spec.template.spec.initContainers = [{name: "i", env: [{name: "P", valueFrom: {secretKeyRef: {name: "harbor-database-secret", key: "password"}}}]}]'
row "an optional secretKeyRef" 0 "every consumer runs on its static role" \
  edit "$H" '.spec.template.spec.containers[0].env += [{name: "P", valueFrom: {secretKeyRef: {name: "harbor-database-secret", key: "password", optional: true}}}]'
row "an optional secret volume" 0 "every consumer runs on its static role" \
  edit "$H" '.spec.template.spec.volumes += [{name: "d", secret: {secretName: "harbor-database-secret", optional: true}}]'
row "no static login" 1 "the pod template of deployments harbor/harbor-core does not name its static login harbor_app" \
  edit "$H" 'del(.spec.template.metadata.annotations)'
row "the static login only outside the template" 1 "does not name its static login harbor_app" \
  edit "$H" 'del(.spec.template.metadata.annotations) | .metadata.annotations = {"secrets.openova.io/db-login": "harbor_app"}'
row "a generation not observed" 1 "deployments harbor/harbor-core has not finished rolling out (generation 4, observed 3" \
  edit "$H" '.status.observedGeneration = 3'
row "a replica not updated" 1 "deployments harbor/harbor-core has not finished rolling out" edit "$H" '.status.updatedReplicas = 1'
row "a replica not ready" 1 "deployments harbor/harbor-core has not finished rolling out" edit "$H" '.status.readyReplicas = 1'
# Mid-roll with maxSurge 1: both new pods updated and ready, one old pod left.
row "an old pod left" 1 "deployments harbor/harbor-core has not finished rolling out (generation 4, observed 4; 3 pods, 2 updated" \
  edit "$H" '.status.replicas = 3'
row "a replica not available" 1 "deployments harbor/harbor-core has not finished rolling out" edit "$H" '.status.availableReplicas = 1'
row "no status" 1 "deployments harbor/harbor-core has not finished rolling out" edit "$H" 'del(.status)'
row "a StatefulSet revision behind" 1 "statefulsets keycloak/keycloak has not finished rolling out" edit "$K8" '.status.currentRevision = "r-0"'
row "a consumer not in this region" 0 "deployments harbor/harbor-core does not run in this region" rm "$H"
# Grafana and PowerDNS-Admin are rings a sovereign-admin may switch off, so no
# dependsOn edge orders them (tests/retire-order.sh O2): this check does.
G="$tmp/fix/grafana.deployments.grafana.json"
P="$tmp/fix/powerdns-admin.deployments.powerdns-admin-bp-powerdns-admin.json"
# Grafana's chart names ConfigMap grafana-database-settings in every mode; with
# its static login off (or before SEC-292) the post-render of slot 25 writes no
# db-login annotation and leaves the ConfigMap optional.
row "Grafana with its static login off" 1 "the pod template of deployments grafana/grafana does not name its static login grafana_app" \
  edit "$G" 'del(.spec.template.metadata.annotations) | .spec.template.spec.containers[0].envFrom[-1].configMapRef.optional = true'
row "PowerDNS-Admin still on its owner Secret" 1 "deployments powerdns-admin/powerdns-admin-bp-powerdns-admin still requires Secret pda-shared-database-secret" \
  edit "$P" '.spec.template.spec.containers[0].envFrom += [{secretRef: {name: "pda-shared-database-secret"}}]'
row "PowerDNS-Admin rolling out" 1 "deployments powerdns-admin/powerdns-admin-bp-powerdns-admin has not finished rolling out" \
  edit "$P" '.status.updatedReplicas = 1'
row "the ring of Grafana off" 0 "deployments grafana/grafana does not run in this region" rm "$G"
# A ring is switched off by a delete patch of its label (ADR-0020, S12): the
# namespace stays only if it carries none, and the hook's Role goes into it.
for ns in grafana powerdns-admin; do
  l="$(NS="$ns" yq ea -o=json -I=0 '[select(.kind == "Namespace" and .metadata.name == strenv(NS))] | map(.metadata.labels["catalyst.openova.io/ring"] // "none")' "$kit"/*.yaml)"
  [ "$l" = '["none"]' ] && pass "the kit's Namespace $ns carries no ring label: its ring off keeps it for the gate's Role" \
    || fail "the kit's Namespace $ns: ring labels $l, want one Namespace without one"
done
row "a consumer that cannot be read" 1 "deployments harbor/harbor-core cannot be read" \
  sh -c "rm '$H'; echo 'Error from server (Forbidden): deployments.apps \"harbor-core\" is forbidden' > '${H%.json}.err'"
row "an owner session" 1 "shared-pg-b-1 of Cluster shared-pg-b has 2 open session(s) of owner grafana" sh -c "echo grafana:2 > '$tmp/fix/psql.shared-pg-b-1'"
row "no Cluster" 1 "namespace shared-data holds no Cluster" sh -c ": > '$tmp/fix/clusters'"
row "the Clusters cannot be listed" 1 "the Clusters of namespace shared-data cannot be listed" sh -c "echo forbidden > '$tmp/fix/clusters.err'"
row "no primary" 1 "Cluster shared-pg-c has no running primary instance" rm "$tmp/fix/primary.shared-pg-c"
row "psql fails" 1 "psql in shared-pg-1 of Cluster shared-pg failed" sh -c "echo 'connection refused' > '$tmp/fix/psql.shared-pg-1.err'"
# The stub answers only the gate's owner-session query (the session's user by
# usesysid, an owner by datdba, client backends only, the superuser excluded):
# a gate whose query loses one of them fails.
row "the query names the session's user by name" 1 'no "JOIN pg_catalog.pg_roles r ON r.oid = a.usesysid"' \
  sed -i 's/ON r.oid = a.usesysid/ON r.rolname = a.usename/' "$tmp/gate.sh"
row "the query counts every backend" 1 "no \"WHERE a.backend_type = 'client backend'\"" \
  sed -i "s/WHERE a.backend_type = 'client backend' AND /WHERE /" "$tmp/gate.sh"
row "the query counts the superuser" 1 "no \"AND r.rolname <> 'postgres'\"" \
  sed -i "s/ AND r.rolname <> 'postgres'//" "$tmp/gate.sh"
row "the query takes an owner by its name" 1 'no "EXISTS (SELECT 1 FROM pg_catalog.pg_database d WHERE d.datdba = r.oid)"' \
  sed -i 's/d.datdba = r.oid/d.datname = r.rolname/' "$tmp/gate.sh"
row "the query holds a false condition" 1 "not the gate's owner-session query word for word" \
  sed -i 's/ GROUP BY r.rolname/ AND false GROUP BY r.rolname/' "$tmp/gate.sh"

echo "[bp-postgres] G5b: a region whose Harbor has a database of its own (ADR-0048)"
sed 's/ownDatabase: "\{0,1\}false"\{0,1\}/ownDatabase: "true"/' "$tmp/on.yaml" > "$tmp/own.yaml"
cmp -s "$tmp/on.yaml" "$tmp/own.yaml" && fail "the kit's values carry no ownDatabase for Harbor"
render "$tmp/own.out" shared-pg-retire -f "$tmp/own.yaml" || fail "the gate does not render with Harbor's own database"
K=ConfigMap N=shared-pg-retire-gate yq e -N 'select(.kind == strenv(K) and .metadata.name == strenv(N)) | .data.consumers' "$tmp/own.out" > "$tmp/own.consumers"
if [ "$(cat "$tmp/own.consumers")" = "$(grep -v '^harbor ' "$tmp/consumers")" ] && grep -q '^harbor ' "$tmp/consumers"; then
  pass "the gate checks every consumer but Harbor, which does not use the shared database there"
else
  fail "with Harbor's own database the gate checks: $(tr '\n' ';' < "$tmp/own.consumers")"
fi

echo "[bp-postgres] G6: the window"
for s in 16a-bp-postgres-shared 16c-bp-postgres-shared-b 16d-bp-postgres-shared-c; do
  n="${s#*-}"
  rel="$(N="$n" yq e 'select(.kind == "HelmRelease" and .metadata.name == strenv(N)) | .spec.releaseName' "$kit/$s.yaml")"
  kitvalues "$s.yaml" "$n" true > "$tmp/$n.yaml"
  for r in false true; do
    render "$tmp/$n.$r.out" "$rel" -f "$tmp/$n.yaml" --set "rolePasswords.retired=$r" || fail "$n does not render, retired $r: $(tail -1 "$tmp/$n.$r.out.err")"
    yq ea '[select(.kind == "ExternalSecret") | .spec.target.name + " " + (.spec.target.template.metadata.annotations["reflector.v1.k8s.emberstack.com/reflection-auto-namespaces"] // "")] | .[]' "$tmp/$n.$r.out" | sort > "$tmp/$n.$r.es"
  done
  comm -23 "$tmp/$n.false.es" "$tmp/$n.true.es"
done > "$tmp/gone"
[ -s "$tmp/gone" ] || fail "the retirement removes no Secret: the renders of slots 16a, 16c and 16d are empty"
for cns in grafana harbor keycloak powerdns-admin; do
  gone="$(while read -r name nss; do case ",$nss," in *",$cns,"*) echo "$name" ;; esac; done < "$tmp/gone" | sort | tr '\n' ' ')"
  checked="$(while read -r ns _ _ secrets _; do if [ "$ns" = "$cns" ]; then printf '%s\n' "$secrets" | tr ',' '\n'; fi; done < "$tmp/consumers" | sort | tr '\n' ' ')"
  [ -n "$gone" ] && [ "$gone" = "$checked" ] && pass "namespace $cns loses $gone: the gate checks those" \
    || fail "namespace $cns loses '$gone' at the retirement, the gate checks '$checked'"
done

echo "[bp-postgres] G7: the users that are left"
# orgvalues <own cluster> <host>: the gate's values with the substitutes set.
orgvalues() {
  N=bp-postgres-shared-retire yq e 'select(.kind == "HelmRelease" and .metadata.name == strenv(N)) | .spec.values' "$kit/16c-bp-postgres-shared-b.yaml" \
    | sed "s/\${SOVEREIGN_ENABLE_SHARED_PG:=false}/true/g; s/\${SOVEREIGN_ORG_PG_OWN_CLUSTER:=true}/$1/g; s/\${SOVEREIGN_ORG_PG_HOST:=}/$2/g; s/\${[A-Z_0-9]*:[=-]\([^}]*\)}/\1/g"
}
ORG_WANT='org-services deployments auth org-database-secret org_app
org-services deployments billing org-database-secret org_app
org-services cronjobs billing-erase-ended org-database-secret org_app
org-services deployments ferretdb org-database-secret org_app
org-services deployments organizations org-database-secret org_app
org-services cronjobs organizations-erase-old-documents org-database-secret org_app'
HOST=shared-pg-c-rw.shared-data.svc.cluster.local
cp "$tmp/consumers" "$tmp/default.consumers"
while read -r label own host want; do
  [ "$host" = - ] && host=""
  orgvalues "$own" "$host" > "$tmp/org.yaml"
  render "$tmp/org.out" shared-pg-retire -f "$tmp/org.yaml" || { fail "$label: the gate does not render: $(tail -1 "$tmp/org.out.err")"; continue; }
  K=ConfigMap N="$G0" yq e -N 'select(.kind == strenv(K) and .metadata.name == strenv(N)) | .data.consumers' "$tmp/org.out" > "$tmp/org.consumers"
  got="$(grep '^org-services ' "$tmp/org.consumers" || true)"
  [ "$want" = checked ] && w="$ORG_WANT" || w=""
  [ "$got" = "$w" ] && pass "$label: the Organization services are $want" \
    || fail "$label: the gate checks '$(printf '%s' "$got" | tr '\n' ';')' of org-services, want them $want"
done <<ROWS
own-cluster,no-host true - skipped
own-cluster-off,host-set false $HOST checked
own-cluster-off,no-host false - checked
own-cluster-on,host-set true $HOST checked
ROWS
orgvalues false "$HOST" > "$tmp/org.yaml"
render "$tmp/org.out" shared-pg-retire -f "$tmp/org.yaml" || fail "the gate does not render with the Organization services on the shared instance"
K=ConfigMap N="$G0" yq e -N 'select(.kind == strenv(K) and .metadata.name == strenv(N)) | .data.consumers' "$tmp/org.out" > "$tmp/consumers"
cp "$tmp/consumers" "$tmp/org.consumers"
for w in auth billing ferretdb organizations; do
  grep -q "^org-services deployments $w " "$tmp/consumers" || { fail "the gate has no line for org-services/$w: its rows judge nothing"; continue; }
  # As the chart renders it: the owner's Secret in two variables, no login named.
  row "$w on the shared instance as the owner" 1 "the pod template of deployments org-services/$w does not name its static login org_app" \
    edit "$tmp/fix/org-services.deployments.$w.json" 'del(.spec.template.metadata.annotations)'
  row "$w still on its owner Secret" 1 "deployments org-services/$w still requires Secret org-database-secret" \
    edit "$tmp/fix/org-services.deployments.$w.json" '.spec.template.spec.containers[0].env += [{name: "PG_PASSWORD", valueFrom: {secretKeyRef: {name: "org-database-secret", key: "password"}}}]'
done
r="$(doc "$tmp/org.out" Role org-services "$G0" .rules)"
w='[{"apiGroups":["apps"],"resourceNames":["auth","billing","ferretdb","organizations"],"resources":["deployments"],"verbs":["get"]},{"apiGroups":["batch"],"resourceNames":["billing-erase-ended","organizations-erase-old-documents"],"resources":["cronjobs"],"verbs":["get"]}]'
[ "$r" = "$w" ] && pass "Role org-services/$G0 gets the four Deployments and the two CronJobs alone" || fail "Role org-services/$G0 rules are $r, not $w"
E="$tmp/fix/org-services.cronjobs.billing-erase-ended.json"
if grep -q "^org-services cronjobs billing-erase-ended " "$tmp/consumers"; then
  row "every user on its static role, the CronJob among them" 0 "every consumer runs on its static role" nothing
  row "the CronJob on the shared instance as the owner" 1 "the pod template of cronjobs org-services/billing-erase-ended does not name its static login org_app" \
    edit "$E" 'del(.spec.jobTemplate.spec.template.metadata.annotations)'
  # As the chart renders it: the owner's Secret as a volume.
  row "the CronJob still on its owner Secret" 1 "cronjobs org-services/billing-erase-ended still requires Secret org-database-secret" \
    edit "$E" '.spec.jobTemplate.spec.template.spec.volumes += [{name: "database-login", secret: {secretName: "org-database-secret"}}]'
  row "a Job of the CronJob running" 1 "cronjobs org-services/billing-erase-ended has 1 Job(s) running" \
    edit "$E" '.status.active = [{kind: "Job", name: "billing-erase-ended-1"}]'
  row "the CronJob not in this region" 0 "cronjobs org-services/billing-erase-ended does not run in this region" rm "$E"
else
  fail "the gate has no line for CronJob org-services/billing-erase-ended: its rows judge nothing"
fi
cp "$tmp/default.consumers" "$tmp/consumers"
# <copy> <namespace> of each Secret the retirement removes (the copies for a
# vCluster repeat one of these under a mangled name).
while read -r name nss; do
  case "$name" in *-x-*) continue ;; esac
  for cns in $(printf '%s' "$nss" | tr ',' ' '); do printf '%s %s\n' "$name" "$cns"; done
done < "$tmp/gone" | sort -u > "$tmp/copies"
unused=""
while read -r name cns; do
  if awk -v n="$cns" -v s="$name" '$1 == n && index("," $4 ",", "," s ",") {f = 1} END {exit !f}' "$tmp/org.consumers"; then
    pass "Secret $cns/$name: the gate names its users"
    continue
  fi
  unused="$unused $cns/$name"
  users="$(grep -rlF --exclude-dir=node_modules -- "$name" "$kit" "$repo/platform" "$repo/products" \
    | grep -E '\.(ya?ml|tpl)$' | grep -v -E '/chart/tests/|/bootstrap-kit/16[a-d]-bp-postgres-shared' || true)"
  [ -z "$users" ] && pass "Secret $cns/$name: no user in the kit or in a chart" \
    || fail "Secret $cns/$name goes at the retirement, the gate names no workload of $cns, and it is read in: $(printf '%s' "$users" | sed "s#$repo/##g" | tr '\n' ' ')"
done < "$tmp/copies"
[ "$unused" = " catalyst-system/openova-flow-database-secret powerdns/pdns-database-secret" ] && pass "the copies without a user are the two of PowerDNS and the flow service" \
  || fail "the gate names no user of these copies:$unused; want only those of PowerDNS and the flow service. A new user needs its static role and its line in retireGate.consumers of slot 16c"

[ "$FAIL" -eq 0 ] || { echo "[bp-postgres] retire-gate: FAILED"; exit 1; }
echo "[bp-postgres] retire-gate: all checks passed"
