#!/usr/bin/env bash
# bp-harbor — the core logs in to the shared database as its static role
# (SEC-292, templates/database-static.yaml and the post-render of kit slot 19).
#
# The chart renders as the kit renders it (slot 19's values, its ${VAR:=default}
# defaults put in), then the slot's kustomize patches apply through
# `kubectl kustomize`, as Flux applies them. No cluster.
#
#   L1  shared database (SOVEREIGN_HARBOR_PG_OWN_CLUSTER false): harbor-core
#       runs as ServiceAccount harbor-core, mounts SecretProviderClass
#       harbor-core-db (the copy kit slot 16a writes for namespace harbor,
#       account harbor-core, database registry), starts through the shim, logs
#       in with the user name and the password of one login read as files
#       (harbor_app or its second login, which take turns when the password
#       changes, SOV-664), carries the annotations Reloader and the retire gate
#       read; nothing of the render names Secret harbor-database-secret.
#       harbor-jobservice, which holds the login the core gave it at its
#       start, carries the same Reloader annotation and mounts the same class.
#   L2  the shim: user name and password from the files, then the image's entrypoint; a
#       missing file stops the pod with a sentence (run here with the path and
#       the entrypoint swapped for a scratch directory and a printer).
#   L2b the job service's start, against a stand-in of the core's Service that
#       gives each new connection to one of its copies: with an old copy among
#       them, which still answers with the former and still valid login, it never
#       starts; when every copy answers with the mounted login it starts. No line
#       it prints holds the password or the secret it asks with.
#   L3  own cluster (the kit's default) and the host bridge (the chart alone,
#       cluster false, sync true): no class, no static login, the password
#       variable stays.
#   L4  the register (gate check SEC-G11's census) matches the database login
#       Secret each kit mode writes: harbor-database-secret with the own
#       cluster, none on the shared database; not that name elsewhere.
#   L5  refused, each with its sentence: no account, an account or namespace
#       that is no DNS label, a user that is no role name.
#
# Usage: bash tests/database-static-login.sh [CHART_DIR] (after the chart's
# dependencies are built). Needs: helm, yq v4, jq, kubectl (kustomize only).
export KUBECONFIG=/dev/null LC_ALL=C
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "$chart_dir/../../.." && pwd)"
slot="$repo/clusters/_template/bootstrap-kit/19-harbor.yaml"
hub="$repo/clusters/_template/bootstrap-kit/16a-bp-postgres-shared.yaml"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
eq() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got '$2', want '$3'"; fi; }

# post <own-cluster true|false> <out> [helm args...]: the kit's render after its post-render.
post() {
  local own="$1" out="$2" d="$tmp/k-$1"; shift 2
  mkdir -p "$d"
  sed -e "s/\${SOVEREIGN_HARBOR_PG_OWN_CLUSTER:=true}/$own/g" -e 's/\${SOVEREIGN_FQDN}/t1.omani.works/g' \
    -e 's/\${[A-Za-z_][A-Za-z0-9_]*:[=-]\([^}]*\)}/\1/g' "$slot" \
    | yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-harbor")' > "$d/hr.yaml"
  yq '.spec.values' "$d/hr.yaml" > "$d/values.yaml"
  helm template harbor "$chart_dir" --namespace harbor --api-versions postgresql.cnpg.io/v1 -f "$d/values.yaml" "$@" > "$d/all.yaml" 2> "$d/err" \
    || { fail "the render (own cluster $own) errors: $(tail -1 "$d/err")"; return 1; }
  yq '{"resources": ["all.yaml"], "patches": .spec.postRenderers[0].kustomize.patches}' "$d/hr.yaml" > "$d/kustomization.yaml"
  kubectl kustomize "$d" > "$out" 2> "$d/err" || { fail "the post-render of slot 19 does not apply: $(tail -1 "$d/err")"; return 1; }
}
core() { yq -o=json 'select(.kind == "Deployment" and .metadata.name == "harbor-core")' "$1"; }
# jobservice <render>: the class Reloader rolls the job service for ("-" = none, empty = no Deployment).
# jq puts in the "-": CI's yq v4.44.3 applies a // default to every document select() drops.
jobservice() { yq -o=json 'select(.kind == "Deployment" and .metadata.name == "harbor-jobservice")' "$1" | jq -r '.metadata.annotations["secretproviderclass.reloader.stakater.com/reload"] // "-"'; }

echo "[bp-harbor] L1: shared database"
post false "$tmp/shared.yaml"
core "$tmp/shared.yaml" > "$tmp/core.json"
[ -s "$tmp/core.json" ] || fail "the render holds no Deployment harbor-core"
entry="$(yq 'select(.metadata.name == "bp-postgres-shared")' "$hub" | yq -o=json -I=0 '[.spec.values.databaseCredentials.static[] | select(.namespace == "harbor")]' -)"
eq "slot 16a's static entry of namespace harbor" "$entry" '[{"serviceAccount":"harbor-core","namespace":"harbor","database":"registry","role":"harbor_app","setRole":"harbor"}]'
eq "the core's account" "$(jq -r '.spec.template.spec.serviceAccountName' "$tmp/core.json")" harbor-core
eq "ServiceAccount harbor-core" "$(yq 'select(.kind == "ServiceAccount" and .metadata.name == "harbor-core") | .metadata.namespace + " " + (.automountServiceAccountToken | tostring)' "$tmp/shared.yaml")" "harbor false"
yq 'select(.kind == "SecretProviderClass" and .metadata.name == "harbor-core-db")' "$tmp/shared.yaml" > "$tmp/spc.yaml"
eq "SecretProviderClass harbor-core-db" "$(yq '.spec.provider + " " + .spec.parameters.roleName + " " + .spec.parameters.audience' "$tmp/spc.yaml")" "openbao workload openbao"
eq "the class reads the copy of slot 16a's entry" "$(yq '.spec.parameters.objects' "$tmp/spc.yaml" | yq -o=json -I=0 .)" \
  '[{"objectName":"db-username","secretPath":"secret/data/openova/apps/shared-data/db.static/harbor/harbor-core/registry","secretKey":"username"},{"objectName":"db-password","secretPath":"secret/data/openova/apps/shared-data/db.static/harbor/harbor-core/registry","secretKey":"password"}]'
eq "the core's annotations" "$(jq -c '[.metadata.annotations["secretproviderclass.reloader.stakater.com/reload"], .spec.template.metadata.annotations["secrets.openova.io/db-login"]]' "$tmp/core.json")" '["harbor-core-db","harbor_app"]'
eq "the job service's Reloader annotation" "$(jobservice "$tmp/shared.yaml")" harbor-core-db
jq '.spec.template.spec.containers[] | select(.name == "core")' "$tmp/core.json" > "$tmp/c.json"
eq "the core's own variables of the database login (the shim sets them)" "$(jq -c '[.env[] | select(.name | startswith("POSTGRESQL_")) | {name, value, valueFrom}]' "$tmp/c.json")" \
  '[]'
eq "the core's mount" "$(jq -c '[.volumeMounts[] | select(.name == "openova-db")]' "$tmp/c.json")" '[{"mountPath":"/var/run/secrets/openova","name":"openova-db","readOnly":true}]'
eq "the core's volume" "$(jq -c '[.spec.template.spec.volumes[] | select(.name == "openova-db")]' "$tmp/core.json")" \
  '[{"csi":{"driver":"secrets-store.csi.k8s.io","readOnly":true,"volumeAttributes":{"secretProviderClass":"harbor-core-db"}},"name":"openova-db"}]'
eq "the core's command" "$(jq -c '.command' "$tmp/c.json")" '["/bin/sh","-c"]'
cat > "$tmp/want-shim" <<'EOF'
set -eu
while IFS='=' read -r var file; do
  [ -n "$var" ] || continue
  [ -r "/var/run/secrets/openova/$file" ] || { echo "openova: secret file $file is not mounted" >&2; exit 78; }
  export "$var=$(cat "/var/run/secrets/openova/$file")"
done <<'OPENOVA_ENV_MAP'
POSTGRESQL_USERNAME=db-username
POSTGRESQL_PASSWORD=db-password
OPENOVA_ENV_MAP
exec '/harbor/entrypoint.sh'
EOF
jq -j '.args[0]' "$tmp/c.json" > "$tmp/shim"
if diff "$tmp/want-shim" "$tmp/shim" > "$tmp/shim.diff"; then pass "the core starts through the shim: POSTGRESQL_USERNAME and POSTGRESQL_PASSWORD from their files, then /harbor/entrypoint.sh"
else fail "the core's shim differs: $(tr '\n' ';' < "$tmp/shim.diff")"; fi
n="$(grep -c 'harbor-database-secret' "$tmp/shared.yaml" || true)"
eq "the lines of the render that name harbor-database-secret" "$n" 0

echo "[bp-harbor] L2: the shim"
mkdir -p "$tmp/files"
sed -e "s#/var/run/secrets/openova#$tmp/files#g" -e "s#^exec '/harbor/entrypoint.sh'\$#exec printenv POSTGRESQL_USERNAME POSTGRESQL_PASSWORD#" "$tmp/shim" > "$tmp/shim.sh"
printf 'harbor_app_b' > "$tmp/files/db-username"
printf 'p4ss' > "$tmp/files/db-password"
out="$(sh "$tmp/shim.sh" 2>&1)" && rc=0 || rc=$?
eq "the shim with the files" "$(tr '\n' ' ' <<<"$out")rc=$rc" "harbor_app_b p4ss rc=0"
rm "$tmp/files/db-password"
out="$(sh "$tmp/shim.sh" 2>&1)" && rc=0 || rc=$?
eq "the shim without db-password" "$out rc=$rc" "openova: secret file db-password is not mounted rc=78"
printf 'p4ss' > "$tmp/files/db-password"
rm "$tmp/files/db-username"
out="$(sh "$tmp/shim.sh" 2>&1)" && rc=0 || rc=$?
eq "the shim without db-username" "$out rc=$rc" "openova: secret file db-username is not mounted rc=78"

echo "[bp-harbor] L2b: the job service starts with the mounted login or not at all"
yq -o=json 'select(.kind == "Deployment" and .metadata.name == "harbor-jobservice")' "$tmp/shared.yaml" > "$tmp/job.json"
eq "the job service's account" "$(jq -r '.spec.template.spec.serviceAccountName' "$tmp/job.json")" harbor-core
eq "the job service's volume" "$(jq -c '[.spec.template.spec.volumes[] | select(.name == "openova-db")]' "$tmp/job.json")" \
  '[{"csi":{"driver":"secrets-store.csi.k8s.io","readOnly":true,"volumeAttributes":{"secretProviderClass":"harbor-core-db"}},"name":"openova-db"}]'
jq '.spec.template.spec.containers[] | select(.name == "jobservice")' "$tmp/job.json" > "$tmp/j.json"
eq "the job service's mount" "$(jq -c '[.volumeMounts[] | select(.name == "openova-db")]' "$tmp/j.json")" '[{"mountPath":"/var/run/secrets/openova","name":"openova-db","readOnly":true}]'
eq "the job service keeps its other mounts" "$(jq -c '[.volumeMounts[].mountPath] | sort' "$tmp/j.json")" '["/etc/jobservice/config.yml","/var/log/jobs","/var/run/secrets/openova"]'
# The stand-ins: curl, which answers as copy (number of the question) modulo the
# number of copies, and the image's entrypoint, which takes its login from the
# core as the job service does.
mkdir -p "$tmp/bin"
cat > "$tmp/bin/curl" <<'EOF'
#!/bin/sh
for last in "$@"; do :; done
[ "$last" = "http://harbor-core:80/api/v2.0/internalconfig" ] || { echo "asked $last" >&2; exit 3; }
[ "$(cat)" = "Authorization: Harbor-Secret s3cret" ] || exit 22
n=$(($(cat "$STAND/asked") + 1)); echo "$n" > "$STAND/asked"
[ -s "$STAND/copies" ] || exit 7
name="$(sed -n "$((n % $(wc -l < "$STAND/copies") + 1))p" "$STAND/copies")"
printf '{"postgresql_sslmode":{"editable":false,"value":"require"},"postgresql_password":{"editable":false,"value":"p4ss"},"postgresql_username":{"editable":false,"value":"%s"},"robot_name_prefix":{"editable":true,"value":"harbor_app"}}' "$name"
EOF
cat > "$tmp/bin/entrypoint" <<'EOF'
#!/bin/sh
echo started
EOF
chmod +x "$tmp/bin/curl" "$tmp/bin/entrypoint"
# The container's own command, or the image's entrypoint where it names none.
jq -j 'if .command then .args[0] else "exec /harbor/entrypoint.sh\n" end' "$tmp/j.json" \
  | sed -e "s#/var/run/secrets/openova#$tmp/files#g" -e "s#/harbor/entrypoint.sh#$tmp/bin/entrypoint#" > "$tmp/job.sh"
# start <login mounted> <login of each copy...>: what the job service prints, and its exit code.
start() {
  local own="$1" rc=0; shift
  printf '%s' "$own" > "$tmp/files/db-username"
  echo "${FIRST:-0}" > "$tmp/asked"
  printf '%s\n' "$@" | sed '/^$/d' > "$tmp/copies"
  STAND="$tmp" PATH="$tmp/bin:$PATH" CORE_URL=http://harbor-core:80 JOBSERVICE_SECRET=s3cret sh "$tmp/job.sh" > "$tmp/said" 2>&1 || rc=$?
  if grep -qE 'p4ss|s3cret' "$tmp/said"; then fail "the job service prints a secret"; fi
  echo "$(tr '\n' ' ' < "$tmp/said")rc=$rc"
}
held="openova: a copy of the core does not use the database login harbor_app_b yet"
eq "every copy of the core is replaced" "$(start harbor_app_b harbor_app_b harbor_app_b)" "started rc=0"
eq "every copy of the core is an old one" "$(start harbor_app_b harbor_app harbor_app)" "$held (question 1); starting again rc=75"
# The first answers come from the new copy: one question is not enough.
eq "one of three copies is an old one" "$(start harbor_app_b harbor_app_b harbor_app_b harbor_app)" "$held (question 2); starting again rc=75"
FIRST=11 eq "no login begins another one's name" "$(start harbor_app harbor_app_b harbor_app_b)" "openova: a copy of the core does not use the database login harbor_app yet (question 1); starting again rc=75"
eq "the core does not answer" "$(start harbor_app_b "")" "openova: the core does not answer (question 1); starting again rc=75"
eq "it asks thirty times" "$(start harbor_app_b harbor_app_b > /dev/null; cat "$tmp/asked")" 30
rm "$tmp/files/db-username"
eq "the job service without db-username" "$(sh "$tmp/job.sh" 2>&1 || true)" "openova: secret file db-username is not mounted"

echo "[bp-harbor] L3: own cluster and host bridge"
post true "$tmp/own.yaml"
# The host bridge is a placement of the chart, not of the kit (slot 19 sets
# both switches from one variable): the chart's render alone.
helm template harbor "$chart_dir" --namespace harbor --set postgres.cluster.enabled=false --set postgres.databaseSecretSync.enabled=true > "$tmp/bridge.yaml"
for f in own bridge; do
  core "$tmp/$f.yaml" > "$tmp/$f.json"
  [ -s "$tmp/$f.json" ] || fail "$f: the render holds no Deployment harbor-core"
  eq "$f: the classes harbor-core-db" "$(yq 'select(.kind == "SecretProviderClass" and .metadata.name == "harbor-core-db") | .metadata.name' "$tmp/$f.yaml" | grep -c . || true)" 0
  eq "$f: the job service's Reloader annotation" "$(jobservice "$tmp/$f.yaml")" -
  eq "$f: the job service's command and account" "$(yq -o=json 'select(.kind == "Deployment" and .metadata.name == "harbor-jobservice")' "$tmp/$f.yaml" | jq -c '[.spec.template.spec.serviceAccountName, .spec.template.spec.containers[0].command]')" '[null,null]'
  eq "$f: POSTGRESQL_PASSWORD" "$(jq -c '[.spec.template.spec.containers[] | select(.name == "core") | .env[] | select(.name == "POSTGRESQL_PASSWORD") | .valueFrom.secretKeyRef.name]' "$tmp/$f.json")" '["harbor-database-secret"]'
done
eq "own: the core's login annotation and command" "$(jq -c '[.spec.template.metadata.annotations["secrets.openova.io/db-login"], (.spec.template.spec.containers[] | select(.name == "core") | .command)]' "$tmp/own.json")" '[null,null]'

echo "[bp-harbor] L4: the register matches the database login Secret of each mode"
# Gate check SEC-G11 matches every Secret of a region against the register
# (scripts/check-secret-object-register.sh --census). The Secret of Harbor's
# database login each kit mode writes is the sync Job's DEST_SECRET: harbor-
# database-secret with the own cluster, none on the shared database. Each list
# matches in full; the same name in another namespace and the old copy of the
# management vcluster do not.
for f in own shared; do
  yq 'select(.kind == "Job") | .spec.template.spec.containers[].env[] | select(.name == "DEST_SECRET") | .value' "$tmp/$f.yaml" > "$tmp/$f.names"
  : > "$tmp/$f.tsv"
  while read -r s; do printf 'harbor\t%s\tOpaque\n' "$s" >> "$tmp/$f.tsv"; done < "$tmp/$f.names"
  bash "$repo/scripts/check-secret-object-register.sh" --census "$tmp/$f.tsv" > "$tmp/$f.census" || fail "$f: the census errors: $(cat "$tmp/$f.census")"
done
eq "own: the census of the database login Secret" "$(jq -c '[.judged, .matched, .unmatched]' "$tmp/own.census")" '[1,1,[]]'
eq "shared: the census of the database login Secret" "$(jq -c '[.judged, .matched, .unmatched]' "$tmp/shared.census")" '[0,0,[]]'
printf 'catalyst\tharbor-database-secret\tOpaque\nharbor\tharbor-database-secret-x-harbor-x-mgmt-vcluster\tOpaque\n' > "$tmp/probe.tsv"
bash "$repo/scripts/check-secret-object-register.sh" --census "$tmp/probe.tsv" > "$tmp/probe.census" || fail "the census of the probe errors: $(cat "$tmp/probe.census")"
eq "the names outside the entry" "$(jq -c '.unmatched' "$tmp/probe.census")" '["catalyst/harbor-database-secret","harbor/harbor-database-secret-x-harbor-x-mgmt-vcluster"]'

echo "[bp-harbor] L5: refusals"
refuse() { # refuse <label> <sentence> <helm args...>
  local label="$1" say="$2"; shift 2
  if helm template harbor "$chart_dir" --namespace harbor --set postgres.cluster.enabled=false --set postgres.databaseSecretSync.enabled=false "$@" > /dev/null 2> "$tmp/refuse.err"; then
    fail "$label: rendered"
  elif grep -qF -- "$say" "$tmp/refuse.err"; then pass "$label: refused ($say)"
  else fail "$label: refused without '$say': $(tail -1 "$tmp/refuse.err")"; fi
}
refuse "no account" "harbor.core.serviceAccountName is empty on the shared database" --set harbor.core.serviceAccountName=
refuse "an account that is no DNS label" 'harbor.core.serviceAccountName "Core_1" is not a DNS label' --set harbor.core.serviceAccountName=Core_1
refuse "a namespace that is no DNS label" 'sharedDatabase.namespace "" is not a DNS label' --set sharedDatabase.namespace=
refuse "a user that is no role name" 'harbor.database.external.username "har-bor" is not [a-z_][a-z0-9_]*' --set harbor.database.external.username=har-bor

[ "$FAIL" -eq 0 ] || { echo "[bp-harbor] database-static-login: FAILED"; exit 1; }
echo "[bp-harbor] database-static-login: all checks passed"
