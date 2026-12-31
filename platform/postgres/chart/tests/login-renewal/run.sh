#!/usr/bin/env bash
# SEC-644: upgrades servers through Helm against a real Kubernetes API server and
# a real PostgreSQL, and reads what became of their logins.
#
#   handed  installed by the chart as it was before SEC-616: its login was copied
#           into every namespace. The upgrade leaves one new login, no copy, the
#           old password refused and the application logged in with the new one.
#   halfway the same, but the first upgrade stops after the login changed: the
#           next one finishes the work and does not change the login again.
#   rolled  as halfway, and the failed upgrade is rolled back, as Flux does by
#           default: the old chart hands the new login on, so the next upgrade
#           renews that one too.
#   kept    installed by today's chart: the upgrade changes nothing.
#   A second upgrade changes nothing in any of them.
#
# Real here: helm, kubectl, the API server with RBAC, every command of the Job
# with the rights of its ServiceAccount, PostgreSQL's password check. Played by
# this script: CloudNativePG (the Secret, the password of the role), the mirroring
# controller (the copies), the kubelet (runs the Job's commands, gives an
# application the Secret as it is when it starts).
#
# It downloads the API server, so no workflow runs it; ../login-renewal.sh is the
# test of each round. Run it again when the Job of login-renewal.yaml changes.
# Usage: run.sh <work directory> [<chart directory>]
# Needs helm (the chart's dependencies built), go, jq, yq, openssl and a
# PostgreSQL superuser login in the PG* variables. Exit code 0: all held.
set -euo pipefail
export LC_ALL=C
WORK=${1:?usage: run.sh <work directory> [<chart directory>]}
CHART=${2:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}
mkdir -p "$WORK"
WORK=$(cd "$WORK" && pwd)
NS=org-acme
PATH="$(go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.19 use 1.31.0 -p path --bin-dir "$WORK/envtest"):$PATH"
RUN=$(mktemp -d "$WORK/run.XXXXXX")
pids=()
cleanup() {
  touch "$RUN/stop"
  for p in "${pids[@]}"; do kill "$p" 2> /dev/null || true; done
  wait || true
  rm -rf "$RUN"
}
trap cleanup EXIT
rc=0
same() { if [ "$2" = "$3" ]; then echo "PASS $1"; else echo "FAIL $1: got '$2', want '$3'"; rc=1; fi; }
port() { python3 -I -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])'; }

# ---- PostgreSQL: a server of its own port rules, so that a password is checked ----
sql() { psql -X -q -A -t -v ON_ERROR_STOP=1 -c "$1"; }
HBA=$(sql 'show hba_file')
{ echo "local all $(sql 'select current_user') trust"
  echo "host all $(sql 'select current_user') 127.0.0.1/32 trust"
  echo "host all all 127.0.0.1/32 scram-sha-256"; } > "$RUN/hba"
cp "$RUN/hba" "$HBA"
[ "$(sql 'select pg_reload_conf()')" = t ]
DBPORT=$(sql 'show port')

# ---- the API server ----
ETCD=$(port); PEER=$(port); API=$(port)
openssl genrsa -out "$RUN/sa.key" 2048 2> /dev/null
echo 'admin,admin,admin,"system:masters"' > "$RUN/tokens"
etcd --data-dir "$RUN/etcd" --listen-client-urls "http://127.0.0.1:$ETCD" --advertise-client-urls "http://127.0.0.1:$ETCD" \
  --listen-peer-urls "http://127.0.0.1:$PEER" > "$RUN/etcd.log" 2>&1 &
pids+=($!)
kube-apiserver --etcd-servers "http://127.0.0.1:$ETCD" --secure-port "$API" --bind-address 127.0.0.1 --cert-dir "$RUN/certs" \
  --authorization-mode RBAC --token-auth-file "$RUN/tokens" --service-account-issuer https://test.invalid \
  --service-account-key-file "$RUN/sa.key" --service-account-signing-key-file "$RUN/sa.key" \
  --service-cluster-ip-range 10.0.0.0/24 --disable-admission-plugins ServiceAccount > "$RUN/api.log" 2>&1 &
pids+=($!)
export KUBECONFIG="$RUN/admin.yaml"
kubectl config set-cluster here --server "https://127.0.0.1:$API" --insecure-skip-tls-verify > /dev/null
kubectl config set-credentials admin --token admin > /dev/null
kubectl config set-context here --cluster here --user admin > /dev/null
kubectl config use-context here > /dev/null
for _ in $(seq 60); do kubectl get --raw /readyz > /dev/null 2>&1 && break; sleep 1; done
kubectl get --raw /readyz > /dev/null || { tail -20 "$RUN/api.log"; exit 1; }
kubectl apply -f - > /dev/null <<'YAML'
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: { name: clusters.postgresql.cnpg.io }
spec:
  group: postgresql.cnpg.io
  scope: Namespaced
  names: { kind: Cluster, plural: clusters, singular: cluster, listKind: ClusterList }
  versions:
    - name: v1
      served: true
      storage: true
      schema: { openAPIV3Schema: { type: object, x-kubernetes-preserve-unknown-fields: true } }
YAML
kubectl wait --for=condition=Established crd/clusters.postgresql.cnpg.io --timeout=30s > /dev/null
for n in "$NS" org-other shop; do kubectl create namespace "$n" > /dev/null; done

# ---- the players ----
secret() { kubectl -n "$NS" get secret "$1-app" -o json 2> /dev/null; }
operator() { # one look of CloudNativePG at the Cluster $1
  local marks pw
  marks=$(kubectl -n "$NS" get cluster "$1" -o json | jq -c .spec.inheritedMetadata.annotations)
  if ! secret "$1" > /dev/null; then
    pw=$(openssl rand -hex 16)
    jq -n --arg n "$1" --arg p "$pw" --argjson a "$marks" '{apiVersion: "v1", kind: "Secret", type: "kubernetes.io/basic-auth",
      metadata: {name: ($n + "-app"), annotations: $a}, stringData: {username: $n, password: $p, dbname: "postgres", host: ($n + "-rw"), port: "5432"}}' \
      | kubectl -n "$NS" create -f - > /dev/null
    echo "$1" >> "$RUN/logins-made"
    # The server takes the password a moment later than the Secret is there.
    sleep 1
    sql "do \$\$ begin if not exists (select 1 from pg_roles where rolname = '$1') then create role \"$1\" login; end if; end \$\$; alter role \"$1\" password '$pw'"
  else
    kubectl -n "$NS" patch secret "$1-app" --type=merge -p "{\"metadata\":{\"annotations\":$marks}}" > /dev/null
  fi
}
reflector() { # copies while the mark is "true"; taking copies away is left to the Job
  local s
  s=$(secret "$1") || return 0
  [ "$(jq -r '.metadata.annotations["reflector.v1.k8s.emberstack.com/reflection-auto-enabled"]' <<< "$s")" = true ] || return 0
  for n in default org-other shop; do
    jq --arg n "$n" --arg r "$NS/$1-app" '{apiVersion, kind, type, data, metadata: {name: .metadata.name, namespace: $n,
      annotations: {"reflector.v1.k8s.emberstack.com/reflects": $r, "reflector.v1.k8s.emberstack.com/auto-reflects": "True"}}}' <<< "$s" \
      | kubectl apply -f - > /dev/null
  done
}
controllers() {
  while [ ! -e "$RUN/stop" ]; do
    for c in $(kubectl -n "$NS" get clusters -o json | jq -r '.items[].metadata.name'); do operator "$c"; reflector "$c"; done || true
    sleep 0.3
  done
}
login() { PGHOST=127.0.0.1 PGPORT=$DBPORT PGDATABASE=postgres PGUSER=$1 PGPASSWORD=$2 psql -X -w -A -t -c 'select 1' 2> /dev/null || echo refused; }
password() { secret "$1" | jq -r '.data.password | @base64d'; }

step() { # runs container $2 of the Job $1 as its ServiceAccount
  local d="$RUN/pod" c a s k env=() args=()
  c=$(jq -c --arg n "$2" '.spec.template.spec | (.initContainers + .containers)[] | select(.name == $n)' <<< "$1")
  mapfile -t args < <(jq -r '.args[]' <<< "$c")
  if [ "$(jq -r '.command[0]' <<< "$c")" = kubectl ]; then
    for a in "${!args[@]}"; do args[a]=${args[a]//\/etc\/login-renewal/$d}; args[a]=${args[a]//=\/work/=$d/cache}; done
    env -u KUBECONFIG kubectl "${args[@]}"
  else
    while IFS=$'\t' read -r a s k; do env+=("$a=$(kubectl -n "$NS" get secret "$s" -o json | jq -r --arg k "$k" '.data[$k] | @base64d')"); done \
      < <(jq -r '.env[] | select(.valueFrom) | [.name, .valueFrom.secretKeyRef.name, .valueFrom.secretKeyRef.key] | @tsv' <<< "$c")
    env -i PATH="$PATH" "${env[@]}" PGHOST=127.0.0.1 PGPORT="$DBPORT" psql "${args[@]}"
  fi
}
kubelet() { # runs each new Job; file $RUN/stop-before names a step at which the Job fails
  local job name sa d="$RUN/pod" ok i s now
  while [ ! -e "$RUN/stop" ]; do
    for name in $(kubectl -n "$NS" get jobs -o json | jq -r '.items[] | select(.status.conditions == null) | .metadata.name'); do
      job=$(kubectl -n "$NS" get job "$name" -o json)
      sa=$(jq -r .spec.template.spec.serviceAccountName <<< "$job")
      rm -rf "$d"; mkdir -p "$d/cache"
      kubectl -n "$NS" get configmap "$name" -o json > "$d/cm"
      for i in mark.json copies.json; do jq -r --arg k "$i" '.data[$k]' "$d/cm" > "$d/$i"; done
      kubectl -n "$NS" create token "$sa" > "$d/token"
      jq -r .data.kubeconfig "$d/cm" | D="$d" S="https://127.0.0.1:$API" yq '.clusters[0].cluster = {"server": strenv(S), "insecure-skip-tls-verify": true}
        | .users[0].user.tokenFile = strenv(D) + "/token"' > "$d/kubeconfig"
      ok=Complete
      for s in $(jq -r '.spec.template.spec | (.initContainers + .containers)[].name' <<< "$job"); do
        if [ "$(cat "$RUN/stop-before" 2> /dev/null)" = "$s" ]; then ok=Failed; break; fi
        for i in $(seq 8); do
          if step "$job" "$s" >> "$RUN/job.log" 2>&1; then i=0; break; fi
          sleep 0.5
        done
        [ "$i" = 0 ] || { echo "step $s failed" >> "$RUN/job.log"; ok=Failed; break; }
        echo "$s" >> "$RUN/steps"
      done
      now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
      jq -n --arg t "$now" --arg ok "$ok" '{status: ({startTime: $t, conditions: [{type: (if $ok == "Complete" then "SuccessCriteriaMet" else "FailureTarget" end), status: "True", lastTransitionTime: $t},
        {type: $ok, status: "True", lastTransitionTime: $t}]} + (if $ok == "Complete" then {completionTime: $t, succeeded: 1} else {failed: 1} end))}' > "$d/status"
      kubectl -n "$NS" patch job "$name" --subresource=status --type=merge --patch-file "$d/status" >> "$RUN/job.log" 2>&1 || true
    done
    sleep 0.3
  done
}
controllers >> "$RUN/players.log" 2>&1 &
pids+=($!)
kubelet >> "$RUN/players.log" 2>&1 &
pids+=($!)

# ---- the charts and the servers ----
cp -R "$CHART" "$RUN/old"
rm -f "$RUN/old/templates/login-renewal.yaml"
sed -i -e 's#\(reflection-a[a-z-]*\): "false"#\1: "true"#' -e 's#include "bp-postgres.loginRenewal" .#""#' "$RUN/old/templates/cluster.yaml"
[ "$(grep -c 'reflection-a[a-z-]*: "true"' "$RUN/old/templates/cluster.yaml")" = 2 ] || { echo "the marks of the Cluster are not two lines"; exit 1; }
chart() { helm "$1" "$2" "$3" --namespace "$NS" --set "instance.name=$2" --set "instance.namespace=$NS" --timeout 90s > "$RUN/helm.log" 2>&1; }
app() { # an application that reads the login of $1 when it starts
  kubectl -n "$NS" create deployment "app-$1" --image=app -o json --dry-run=client \
    | jq --arg s "$1-app" '.spec.template.spec.containers[0].env = [{name: "PASS", valueFrom: {secretKeyRef: {name: $s, key: "password"}}}]' \
    | kubectl -n "$NS" create -f - > /dev/null
}
starts() { kubectl -n "$NS" get deployment "app-$1" -o json | jq -r '.spec.template.metadata.annotations["kubectl.kubernetes.io/restartedAt"] // "never"'; }
copies() { kubectl get secrets -A -o json | jq --arg r "$NS/$1-app" '[.items[] | select(.metadata.annotations["reflector.v1.k8s.emberstack.com/reflects"] == $r)] | length'; }
due() { kubectl -n "$NS" get cluster "$1" -o json | jq -r '.metadata.annotations["openova.io/login-renewal"] // "none"'; }
made() { grep -cx "$1" "$RUN/logins-made"; }
left() { kubectl get roles,rolebindings,jobs,serviceaccounts,configmaps -A -o json | jq '[.items[] | select(.metadata.name | endswith("-login-renewal"))] | length'; }
settle() { sleep 8; }

for s in handed halfway rolled; do chart install "$s" "$RUN/old"; app "$s"; done
chart install kept "$CHART"; app kept
settle
declare -A old
for s in handed halfway rolled kept; do old[$s]=$(password "$s"); same "$s: the application logs in before the upgrade" "$(login "$s" "${old[$s]}")" 1; done
same "handed: copies before the upgrade" "$(copies handed)" 3
same "kept: copies before the upgrade" "$(copies kept)" 0
cat > "$RUN/state.jq" <<'JQ'
[.items[] | select(.metadata.name | test("^(app-)?kept")) | {kind, metadata: (.metadata | {name, uid, annotations, labels}), data, spec}]
JQ
state() { kubectl -n "$NS" get secrets,deployments,clusters,roles,jobs -o json | jq -S -f "$RUN/state.jq" | grep -v 'meta.helm.sh'; }
state > "$RUN/kept.before"

for s in handed kept; do chart upgrade "$s" "$CHART" || { cat "$RUN/helm.log" "$RUN/job.log"; same "$s: the upgrade" failed passed; }; done
settle
same "handed: the steps, in order" "$(tr '\n' ' ' < "$RUN/steps")" "mark copies change created login restart done "
echo restart > "$RUN/stop-before"
got=passed; chart upgrade halfway "$CHART" || got=failed
same "halfway: the upgrade whose Job stops before the restart" "$got" failed
same "halfway: the application was not restarted, and the renewal stays due" "$(starts halfway) $([ "$(due halfway)" != none ] && echo due)" "never due"
got=passed; chart upgrade rolled "$CHART" || got=failed
helm rollback rolled 1 --namespace "$NS" > "$RUN/helm.log" 2>&1 || got="$got, not rolled back"
settle
same "rolled: the rollback hands the new login on" "$got $(copies rolled)" "failed 3"
handed_again=$(password rolled)
rm "$RUN/stop-before"
chart upgrade rolled "$CHART" || { cat "$RUN/helm.log" "$RUN/job.log"; same "rolled: the next upgrade" failed passed; }
chart upgrade halfway "$CHART" || { cat "$RUN/helm.log" "$RUN/job.log"; same "halfway: the next upgrade" failed passed; }
settle

for s in handed halfway rolled; do
  new=$(password "$s")
  same "$s: no copy is left" "$(copies "$s")" 0
  same "$s: logins made, the first included" "$(made "$s")" "$([ "$s" = rolled ] && echo 3 || echo 2)"
  same "$s: the old password" "$(login "$s" "${old[$s]}")" refused
  same "$s: the application was restarted" "$([ "$(starts "$s")" != never ] && echo yes)" yes
  same "$s: the login it read then" "$(login "$s" "$new")" 1
  same "$s: nothing is due" "$(due "$s")" none
done
same "rolled: the password that was handed on again" "$(login rolled "$handed_again")" refused
state > "$RUN/kept.after"
same "kept: the login, the Cluster and the application" "$(diff "$RUN/kept.before" "$RUN/kept.after" && echo unchanged)" unchanged
same "no object of a renewal is left" "$(left)" 0

steps=$(wc -l < "$RUN/steps")
for s in handed halfway rolled kept; do old[$s]="$(password "$s") $(starts "$s")"; chart upgrade "$s" "$CHART" || same "$s: the second upgrade" failed passed; done
settle
for s in handed halfway rolled kept; do same "$s: a second upgrade changes nothing" "$(password "$s") $(starts "$s")" "${old[$s]}"; done
same "a second upgrade runs no step" "$(wc -l < "$RUN/steps")" "$steps"
[ "$rc" = 0 ] || tail -q -n 30 "$RUN/job.log" "$RUN/players.log" | cut -c1-300
exit "$rc"
