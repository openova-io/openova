#!/usr/bin/env bash
# bp-wordpress-tenant — the WordPress of one region logs in as the static role
# of OpenBao's database engine (SEC-290, variant C of spike SEC-280).
#
# Cases, each read from a `helm template` render in namespace acme:
#
#   E1  one region: the CNPG Cluster declares in managed.roles exactly the
#       owner wordpress with login false and wordpress_app with login,
#       inRoles [wordpress] and no passwordSecret; it keeps bootstrap.initdb
#       with the owner's Secret wordpress-db-app-credentials and turns
#       superuser access off;
#   E2  one region: the WordPress container and both hook Jobs log in as
#       wordpress_app, and the SecretProviderClass reads its password at
#       db/static-creds/acme.wp-bp-wordpress-tenant.wordpress;
#   E3  one region: the binder of platform/secrets-lib for Cluster
#       wordpress-db: ConfigMap wordpress-db-openbao-db-roles holds exactly
#       the static role acme.wp-bp-wordpress-tenant.wordpress (database
#       wordpress, role wordpress_app, its sessions the owner's role), and Job
#       openbao-db-bind-<hash> runs as wp-openbao-db-binder in acme;
#   E4  one region: NetworkPolicy wordpress-db-allow-openbao-db-engine opens
#       port 5432 of the Cluster's instances to the OpenBao server pods of
#       namespace openbao and to nothing else; networkPolicy.enabled=false
#       renders none;
#   E5  databaseCredentials.dynamic adds the dynamic role
#       acme.reports.wordpress.ro (ttl 2m) to the ConfigMap;
#   E6  two regions: none of it: no binder, no managed role, superuser
#       access on, the pods log in as the owner (SEC-213, until SEC-291);
#       databaseCredentials.dynamic there fails the render;
#   E7  an owner that is no PostgreSQL role name fails the render in one
#       region.
#
# Every expected value is written here, not read from the render under test.
#
# Usage: bash tests/db-credentials-render.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"

if [ ! -f charts/secrets-lib-0.1.0.tgz ] || [ ! -f charts/topology-lib-0.1.0.tgz ] || [ ! -f charts/common-0.1.3.tgz ]; then
  helm dependency build >/dev/null
fi

A="hw-me-east-215-a-rtz-prod"
B="hw-me-east-215-b-rtz-prod"
COMMON=(--namespace acme --set adminUser.email=admin@acme.example.local --api-versions postgresql.cnpg.io/v1)
TWO=(--set openova.topology.mode=active-hot-standby --set database.topology.promotion.mechanism=manual --set openova.application.name=blog
  --set "openova.topology.self=$A" --set "openova.topology.primary=$A" --set "openova.topology.peers={$B}")

helm template wp . "${COMMON[@]}" > "$TMP/one.yaml"
helm template wp . "${COMMON[@]}" --set networkPolicy.enabled=false > "$TMP/nonp.yaml"
helm template wp . "${COMMON[@]}" --set-json 'databaseCredentials.dynamic=[{"serviceAccount":"reports","database":"wordpress","mode":"ro","ttl":"2m"}]' > "$TMP/dyn.yaml"
helm template blog-rtz-a . "${COMMON[@]}" "${TWO[@]}" > "$TMP/a.yaml"

fails=0
pass() { printf '  PASS  %s\n' "$1"; }
fail() { printf '  FAIL  %s\n' "$1"; fails=$((fails + 1)); }
# e <file> <expression>: one yq evaluation per document, the empty answers and
# separators dropped; a failed evaluation fails the caller (set -e).
e() { local o; o="$(yq e "$2" "$1")" || return 1; printf '%s\n' "$o" | grep -v -x -e "---" -e "" -e null || true; }

# E1
roles="$(e "$TMP/one.yaml" 'select(.kind == "Cluster") | .spec.managed.roles | to_json(0)')"
boot="$(e "$TMP/one.yaml" 'select(.kind == "Cluster") | .spec.bootstrap.initdb.owner + " " + .spec.bootstrap.initdb.secret.name + " " + (.spec.enableSuperuserAccess | tostring)')"
if [ "$roles" = '[{"name":"wordpress","ensure":"present","login":false},{"name":"wordpress_app","ensure":"present","login":true,"inRoles":["wordpress"]}]' ] \
  && [ "$boot" = "wordpress wordpress-db-app-credentials false" ]; then
  pass "E1 managed.roles: wordpress login false, wordpress_app login in wordpress, no passwordSecret; initdb owner Secret kept; no superuser access"
else fail "E1 roles $roles; initdb and superuser: '$boot'"; fi

# E2
users="$(e "$TMP/one.yaml" 'select(.kind == "Deployment" or .kind == "Job") | .metadata.name + " " + ([.spec.template.spec.containers[].env[]? | select(.name == "WORDPRESS_DB_USER" or .name == "WP_DB_USER") | .value] | join(","))' | grep -v ' $' | LC_ALL=C sort)"
want_users='wp-bp-wordpress-tenant wordpress_app
wp-bp-wordpress-tenant-admin-user wordpress_app
wp-bp-wordpress-tenant-oidc-config wordpress_app'
spc="$(e "$TMP/one.yaml" 'select(.kind == "SecretProviderClass") | .metadata.name + " " + .spec.parameters.objects' | tr '\n' ' ')"
if [ "$users" = "$want_users" ] && [ "$spc" = "wp-bp-wordpress-tenant-db-password - objectName: db-password   secretPath: db/static-creds/acme.wp-bp-wordpress-tenant.wordpress   secretKey: password - objectName: db-username   secretPath: db/static-creds/acme.wp-bp-wordpress-tenant.wordpress   secretKey: username " ]; then
  pass "E2 the WordPress container and both Jobs name wordpress_app where no file does; the class reads user name and password, of one login, at db/static-creds/acme.wp-bp-wordpress-tenant.wordpress"
else fail "E2 users: $(printf '%s|' "$users"); class: '$spc'"; fi

# E3
cm="$(e "$TMP/one.yaml" 'select(.kind == "ConfigMap" and .metadata.name == "wordpress-db-openbao-db-roles") | .metadata.namespace + " " + (.data | to_json(0))')"
job="$(e "$TMP/one.yaml" 'select(.kind == "Job" and .metadata.labels["app.kubernetes.io/name"] == "openbao-db-binder") | .metadata.namespace + " " + .metadata.name + " " + .spec.template.spec.serviceAccountName + " " + ([.spec.template.spec.containers[0].env[] | select(.name == "DB_CLUSTER" or .name == "DB_NAMESPACE") | .value] | join(","))')"
if [ "$cm" = 'acme {"acme.wp-bp-wordpress-tenant.wordpress":"{\"database\":\"wordpress\",\"role\":\"wordpress_app\",\"serviceAccount\":\"wp-bp-wordpress-tenant\",\"setRole\":\"wordpress\"}"}' ] \
  && grep -q -x -E 'acme openbao-db-bind-[0-9a-f]{10} wp-openbao-db-binder acme,wordpress-db' <<<"$job"; then
  pass "E3 the binder of Cluster wordpress-db: one static role, wordpress_app taking the owner's role; Job ${job#acme }"
else fail "E3 roles ConfigMap '$cm'; Job '$job'"; fi

# E4
np="$(e "$TMP/one.yaml" 'select(.kind == "NetworkPolicy" and .metadata.name == "wordpress-db-allow-openbao-db-engine") | to_json(0)')"
np_spec="$(printf '%s' "$np" | yq -p json -o json -I 0 '.spec' 2>/dev/null || true)"
nonp="$(e "$TMP/nonp.yaml" 'select(.kind == "NetworkPolicy" and .metadata.name == "wordpress-db-allow-openbao-db-engine") | .metadata.name')"
if [ "$np_spec" = '{"podSelector":{"matchLabels":{"cnpg.io/cluster":"wordpress-db"}},"policyTypes":["Ingress"],"ingress":[{"from":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"openbao"}},"podSelector":{"matchLabels":{"app.kubernetes.io/name":"openbao","component":"server"}}}],"ports":[{"port":5432,"protocol":"TCP"}]}]}' ] \
  && [ -z "$nonp" ]; then
  pass "E4 port 5432 of the instances opens to the OpenBao server pods of namespace openbao only; none with networkPolicy.enabled=false"
else fail "E4 policy spec $np_spec; with networkPolicy off: '$nonp'"; fi

# E5
dyn="$(e "$TMP/dyn.yaml" 'select(.kind == "ConfigMap" and .metadata.name == "wordpress-db-openbao-db-roles") | .data | keys | join(" ")')"
dynv="$(e "$TMP/dyn.yaml" 'select(.kind == "ConfigMap" and .metadata.name == "wordpress-db-openbao-db-roles") | .data["acme.reports.wordpress.ro"]')"
if [ "$dyn" = "acme.reports.wordpress.ro acme.wp-bp-wordpress-tenant.wordpress" ] && [ "$dynv" = '{"database":"wordpress","mode":"ro","serviceAccount":"reports","ttl":"2m"}' ]; then
  pass "E5 databaseCredentials.dynamic adds acme.reports.wordpress.ro (ttl 2m)"
else fail "E5 roles '$dyn', dynamic '$dynv'"; fi

# E6
binder="$(e "$TMP/a.yaml" 'select(.metadata.labels["app.kubernetes.io/name"] == "openbao-db-binder" or (.metadata.name | test("openbao-db"))) | .kind + "/" + .metadata.name')"
roles_a="$(e "$TMP/a.yaml" 'select(.kind == "Cluster") | .spec.managed.roles')"
su_a="$(e "$TMP/a.yaml" 'select(.kind == "Cluster") | .spec.enableSuperuserAccess')"
user_a="$(e "$TMP/a.yaml" 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "WORDPRESS_DB_USER") | .value')"
if helm template blog-rtz-a . "${COMMON[@]}" "${TWO[@]}" --set-json 'databaseCredentials.dynamic=[{"serviceAccount":"reports","database":"wordpress","mode":"ro"}]' > /dev/null 2> "$TMP/a-dyn.err"; then dyn_a=rendered
else dyn_a="$(grep -c -F 'databaseCredentials.dynamic needs one region: the database engine across regions is SEC-291' "$TMP/a-dyn.err" || true)"; fi
if [ -z "$binder" ] && [ -z "$roles_a" ] && [ "$su_a" = true ] && [ "$user_a" = wordpress ] && [ "$dyn_a" = 1 ]; then
  pass "E6 two regions: no binder or managed role, superuser access on, the owner's login; a dynamic entry is refused"
else fail "E6 binder objects '$binder', roles '$roles_a', superuser '$su_a', user '$user_a', dynamic entry: '$dyn_a'"; fi

# E7
if helm template wp . "${COMMON[@]}" --set database.cluster.owner=Word-Press > /dev/null 2> "$TMP/owner.err"; then o7=rendered
else o7="$(grep -c -F 'database.cluster.owner="Word-Press": the owner is a PostgreSQL role' "$TMP/owner.err" || true)"; fi
if [ "$o7" = 1 ]; then pass "E7 an owner that is no PostgreSQL role name fails the render"
else fail "E7 owner Word-Press: $o7 $(tail -n 1 "$TMP/owner.err")"; fi

if [ "$fails" -ne 0 ]; then echo "FAIL: bp-wordpress-tenant database engine ($fails)"; exit 1; fi
echo "PASS: bp-wordpress-tenant logs in as the static role of the database engine (yq $(yq --version | awk '{print $NF}'))"
