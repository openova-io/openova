#!/usr/bin/env bash
# bp-powerdns-admin — PDA logs in to the shared database as its static role
# (SEC-292, templates/_database-static.tpl).
#
# Rendered as kit slot 11a renders it (release powerdns-admin, namespace
# powerdns-admin, the slot's values with its ${VAR:-default} defaults put in):
#
#   P1  shared database (SOVEREIGN_PDA_PG_OWN_CLUSTER false): SecretProviderClass
#       powerdns-admin mounts db-username and db-password from the copy kit
#       slot 16c writes for its static entry of namespace powerdns-admin
#       (account powerdns-admin, database pda, role pda_app); the container
#       starts through the shim, which builds SQLALCHEMY_DATABASE_URI from the
#       two files; no variable reads Secret pda-pg-app; the Deployment carries
#       the reload annotation, the pod template the login annotation.
#   P2  the shim: the URI from the files, then the image's entrypoint; a
#       missing file stops the pod with a sentence (run here with the path and
#       the entrypoint swapped for a scratch directory and a printer).
#   P3  the host, by the rule bp-postgres gives its consumers: <instance>-rw
#       alone, <instance>-mesh-rw with the pair on or both regions set; the
#       topology of slot 11a is the one of slot 16c.
#   P4  own cluster (the kit's default): no file of the login, no shim, no
#       annotation, the URI from Secret pda-pg-app as before.
#   P5  refused, each with its sentence: a namespace or instance that is no
#       DNS label, a database or role that is no role name, no entrypoint.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` after the
# chart's dependencies are built, under the yq of the release (v4.44.3).
export KUBECONFIG=/dev/null LC_ALL=C
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "$chart_dir/../../.." && pwd)"
slot="$repo/clusters/_template/bootstrap-kit/11a-bp-powerdns-admin.yaml"
hub="$repo/clusters/_template/bootstrap-kit/16c-bp-postgres-shared-b.yaml"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
eq() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got '$2', want '$3'"; fi; }

# values <own true|false> <pair> <primary> <replica>: slot 11a's values.
values() {
  sed -e "s/\${SOVEREIGN_PDA_PG_OWN_CLUSTER:=true}/$1/g" -e "s/\${SOVEREIGN_ENABLE_CNPG_PAIR:-false}/$2/g" \
    -e "s/\${SOVEREIGN_PRIMARY_REGION:-}/$3/g" -e "s/\${SOVEREIGN_REPLICA_REGION:-}/$4/g" \
    -e 's/\${SOVEREIGN_FQDN}/t1.omani.works/g' -e 's/\${[A-Za-z_][A-Za-z0-9_]*:[=-]\([^}]*\)}/\1/g' "$slot" \
    | yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-powerdns-admin") | .spec.values'
}
# render <out> <own> <pair> <primary> <replica> [helm args...]
render() {
  local out="$1"; shift
  values "$1" "$2" "$3" "$4" > "$out.values"; shift 4
  helm template powerdns-admin "$chart_dir" --namespace powerdns-admin -f "$out.values" "$@" > "$out" 2> "$out.err" \
    || { fail "the render errors: $(tail -1 "$out.err")"; return 1; }
}
dep() { yq -o=json 'select(.kind == "Deployment" and .metadata.name == "powerdns-admin-bp-powerdns-admin")' "$1"; }
ctr() { dep "$1" | jq '.spec.template.spec.containers[] | select(.name == "powerdns-admin")'; }

echo "[bp-powerdns-admin] P1: shared database"
render "$tmp/shared.yaml" false false "" ""
dep "$tmp/shared.yaml" > "$tmp/dep.json"
[ -s "$tmp/dep.json" ] || fail "the render holds no Deployment powerdns-admin-bp-powerdns-admin"
ctr "$tmp/shared.yaml" > "$tmp/c.json"
entry="$(yq 'select(.metadata.name == "bp-postgres-shared-b")' "$hub" | yq -o=json -I=0 '[.spec.values.databaseCredentials.static[] | select(.namespace == "powerdns-admin")]' -)"
eq "slot 16c's static entry of namespace powerdns-admin" "$entry" '[{"serviceAccount":"powerdns-admin","namespace":"powerdns-admin","database":"pda","role":"pda_app","setRole":"pda"}]'
eq "the Pod's account" "$(jq -r '.spec.template.spec.serviceAccountName' "$tmp/dep.json")" powerdns-admin
eq "the objects of the login in SecretProviderClass powerdns-admin" \
  "$(yq 'select(.kind == "SecretProviderClass" and .metadata.name == "powerdns-admin") | .spec.parameters.objects' "$tmp/shared.yaml" | yq -o=json -I=0 '[.[] | select(.objectName == "db-username" or .objectName == "db-password")]')" \
  '[{"objectName":"db-username","secretPath":"secret/data/openova/apps/shared-data/db.static/powerdns-admin/powerdns-admin/pda","secretKey":"username"},{"objectName":"db-password","secretPath":"secret/data/openova/apps/shared-data/db.static/powerdns-admin/powerdns-admin/pda","secretKey":"password"}]'
eq "the annotations" "$(jq -c '[.metadata.annotations["secretproviderclass.reloader.stakater.com/reload"], .spec.template.metadata.annotations["secrets.openova.io/db-login"]]' "$tmp/dep.json")" '["powerdns-admin","pda_app"]'
eq "the mount of the class" "$(jq -c '[.volumeMounts[] | select(.mountPath == "/var/run/secrets/openova") | .readOnly]' "$tmp/c.json")" '[true]'
eq "the variables that read a Secret of the database" \
  "$(jq -c '[.env[] | select(.valueFrom.secretKeyRef.name == "pda-pg-app" or .valueFrom.secretKeyRef.name == "pda-database-secret") | .name]' "$tmp/c.json")" '[]'
eq "the variables of the database the container sets" "$(jq -c '[.env[] | select(.name == "SQLALCHEMY_DATABASE_URI" or (.name | startswith("SQLA_DB_"))) | .name]' "$tmp/c.json")" '[]'
eq "the lines of the render that name pda-pg-app" "$(grep -c 'pda-pg-app' "$tmp/shared.yaml" || true)" 0
eq "the container's command" "$(jq -c '.command' "$tmp/c.json")" '["/bin/sh","-c"]'
cat > "$tmp/want-shim" <<'EOF'
set -eu
while IFS='=' read -r var file; do
  [ -n "$var" ] || continue
  [ -r "/var/run/secrets/openova/$file" ] || { echo "openova: secret file $file is not mounted" >&2; exit 78; }
  export "$var=$(cat "/var/run/secrets/openova/$file")"
done <<'OPENOVA_ENV_MAP'
PDA_DB_PASSWORD=db-password
PDA_DB_USER=db-username
OPENOVA_ENV_MAP
export SQLALCHEMY_DATABASE_URI="postgresql://${PDA_DB_USER}:${PDA_DB_PASSWORD}@shared-pg-b-rw.shared-data.svc.cluster.local:5432/pda"
exec '/usr/bin/entrypoint.sh' 'gunicorn' 'powerdnsadmin:create_app()'
EOF
jq -j '.args[0]' "$tmp/c.json" > "$tmp/shim"
if diff "$tmp/want-shim" "$tmp/shim" > "$tmp/shim.diff"; then pass "the container starts through the shim: the URI from db-username and db-password, then the image's entrypoint"
else fail "the container's shim differs: $(tr '\n' ';' < "$tmp/shim.diff")"; fi

echo "[bp-powerdns-admin] P2: the shim"
mkdir -p "$tmp/files"
sed -e "s#/var/run/secrets/openova#$tmp/files#g" -e "s#^exec '/usr/bin/entrypoint.sh' .*#exec printenv SQLALCHEMY_DATABASE_URI#" "$tmp/shim" > "$tmp/shim.sh"
printf 'pda_app' > "$tmp/files/db-username"
printf 'Ab3-x' > "$tmp/files/db-password"
out="$(sh "$tmp/shim.sh" 2>&1)" && rc=0 || rc=$?
eq "the shim with both files" "$out rc=$rc" "postgresql://pda_app:Ab3-x@shared-pg-b-rw.shared-data.svc.cluster.local:5432/pda rc=0"
rm "$tmp/files/db-username"
out="$(sh "$tmp/shim.sh" 2>&1)" && rc=0 || rc=$?
eq "the shim without db-username" "$out rc=$rc" "openova: secret file db-username is not mounted rc=78"

echo "[bp-powerdns-admin] P3: the host"
eq "slot 11a's topology is slot 16c's" \
  "$(yq 'select(.kind == "HelmRelease")' "$slot" | yq -o=json -I=0 '.spec.values.sharedDatabase.topology | [.crossRegion, .primaryRegion, .replicaRegion]' -)" \
  "$(yq 'select(.metadata.name == "bp-postgres-shared-b")' "$hub" | yq -o=json -I=0 '.spec.values.topology | [.crossRegion, .primary.region, .replica.region]' -)"
while read -r pair p r want; do
  [ "$p" = - ] && p=""; [ "$r" = - ] && r=""
  render "$tmp/h.yaml" false "$pair" "$p" "$r" || continue
  got="$(ctr "$tmp/h.yaml" | jq -r '.args[0]' | sed -n 's#^export SQLALCHEMY_DATABASE_URI=.*@\([^:]*\):5432/pda"$#\1#p')"
  eq "pair $pair, regions '$p' '$r'" "$got" "$want"
done <<'EOF'
false - - shared-pg-b-rw.shared-data.svc.cluster.local
true - - shared-pg-b-mesh-rw.shared-data.svc.cluster.local
false me-east-215-a - shared-pg-b-rw.shared-data.svc.cluster.local
false - me-east-215-b shared-pg-b-rw.shared-data.svc.cluster.local
false me-east-215-a me-east-215-b shared-pg-b-mesh-rw.shared-data.svc.cluster.local
true me-east-215-a me-east-215-b shared-pg-b-mesh-rw.shared-data.svc.cluster.local
EOF

echo "[bp-powerdns-admin] P4: own cluster"
render "$tmp/own.yaml" true false "" ""
dep "$tmp/own.yaml" > "$tmp/own.json"
[ -s "$tmp/own.json" ] || fail "own: the render holds no Deployment powerdns-admin-bp-powerdns-admin"
eq "own: the objects of the login" "$(yq 'select(.kind == "SecretProviderClass" and .metadata.name == "powerdns-admin") | .spec.parameters.objects' "$tmp/own.yaml" | yq -o=json -I=0 '[.[] | select(.objectName == "db-username" or .objectName == "db-password")]')" '[]'
eq "own: the annotations and the command" \
  "$(jq -c '[.metadata.annotations["secretproviderclass.reloader.stakater.com/reload"], .spec.template.metadata.annotations["secrets.openova.io/db-login"], (.spec.template.spec.containers[] | select(.name == "powerdns-admin") | .command)]' "$tmp/own.json")" '[null,null,null]'
eq "own: SQLALCHEMY_DATABASE_URI" "$(jq -c '[.spec.template.spec.containers[] | select(.name == "powerdns-admin") | .env[] | select(.name == "SQLALCHEMY_DATABASE_URI") | .valueFrom.secretKeyRef]' "$tmp/own.json")" '[{"name":"pda-pg-app","key":"uri"}]'

echo "[bp-powerdns-admin] P5: refusals"
refuse() { # refuse <label> <sentence> <helm args...>
  local label="$1" say="$2"; shift 2
  if helm template powerdns-admin "$chart_dir" --namespace powerdns-admin --set postgres.cluster.enabled=false "$@" > /dev/null 2> "$tmp/refuse.err"; then
    fail "$label: rendered"
  elif grep -qF -- "$say" "$tmp/refuse.err"; then pass "$label: refused ($say)"
  else fail "$label: refused without '$say': $(tail -1 "$tmp/refuse.err")"; fi
}
refuse "a namespace that is no DNS label" 'sharedDatabase.namespace "Shared" is not a DNS label' --set sharedDatabase.namespace=Shared
refuse "no instance" 'sharedDatabase.instance "" is not a DNS label' --set sharedDatabase.instance=
refuse "a database that is no role name" 'sharedDatabase.database "pd-a" is not [a-z_][a-z0-9_]*' --set sharedDatabase.database=pd-a
refuse "a role that is no role name" 'sharedDatabase.role "1pda" is not [a-z_][a-z0-9_]*' --set sharedDatabase.role=1pda
refuse "no entrypoint" 'sharedDatabase.entrypoint is not a non-empty list' --set 'sharedDatabase.entrypoint=null'

[ "$FAIL" -eq 0 ] || { echo "[bp-powerdns-admin] database-static-login: FAILED"; exit 1; }
echo "[bp-powerdns-admin] database-static-login: all checks passed"
