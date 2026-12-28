#!/usr/bin/env bash
# bp-powerdns: the name server never uses the shared database (SEC-645).
#
# Kit slot 16c declares a database pdns on the shared instance shared-pg-b and
# copies its owner's login into namespace powerdns. That owner has no static
# role of OpenBao's database engine and no line in the retire gate of slot 16c,
# which ends the login: right only while PowerDNS logs in to its own Cluster.
#
#   D1  slot 11 holds no substitute that could choose another database
#       (SOVEREIGN_*_PG*), so one render stands for every installation.
#   D2  rendered with the values of slot 11: the chart's own Cluster is there,
#       and each database login a pod reads is a key of that Cluster's Secret.
#   D3  nothing of that render names the shared instances or their login.
#
# Usage: bash tests/database-own-cluster.sh [CHART_DIR] (after the chart's
# dependencies are built). Needs: helm, yq v4. No cluster.
export KUBECONFIG=/dev/null LC_ALL=C
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
slot="$(cd "$chart_dir/../../.." && pwd)/clusters/_template/bootstrap-kit/11-powerdns.yaml"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
NEXT="PowerDNS on the shared instance needs a static role in slot 16c, its login as a mounted file and a line in retireGate.consumers of slot 16c first"

echo "[bp-powerdns] D1: slot 11 has no switch to another database"
sw="$(grep -v '^ *#' "$slot" | grep -oE 'SOVEREIGN_([A-Z]+_)*PG(_[A-Z]+)*' | sort -u | tr '\n' ' ' || true)"
[ -z "$sw" ] && pass "no substitute SOVEREIGN_*_PG*" || fail "slot 11 reads $sw: $NEXT"

echo "[bp-powerdns] D2: the chart's own Cluster"
sed -e 's/\${SOVEREIGN_FQDN}/sov.test/g' -e 's/\${PARENT_DOMAINS_YAML}/[{name: "sov.test", role: "primary"}]/' \
  -e 's/\${SOVEREIGN_WRITER_REGION_ID:=.*}"/"/' -e 's/\${[A-Za-z_][A-Za-z0-9_]*:[=-]\([^}]*\)}/\1/g' "$slot" \
  | yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-powerdns") | .spec.values' > "$tmp/values.yaml"
if ! helm template powerdns "$chart_dir" --namespace powerdns --api-versions postgresql.cnpg.io/v1 -f "$tmp/values.yaml" > "$tmp/r.yaml" 2> "$tmp/err"; then
  fail "the chart does not render with the values of slot 11: $(tail -3 "$tmp/err")"
fi
c="$(yq ea '[select(.kind == "Cluster" and .apiVersion == "postgresql.cnpg.io/v1") | .metadata.name] | join(" ")' "$tmp/r.yaml")"
[ "$c" = pdns-pg ] && pass "Cluster pdns-pg renders" || fail "the render holds the Clusters '$c', not pdns-pg"
# The Secrets a pod template reads a key of the Cluster's Secret by.
logins="$(yq ea -N '[select(.kind == "Deployment" or .kind == "StatefulSet" or .kind == "Job" or .kind == "CronJob") | .. | select(has("secretKeyRef")) | .secretKeyRef | select(.key == "host" or .key == "dbname" or .key == "user" or .key == "username" or .key == "password" or .key == "uri") | .name] | unique | .[]' "$tmp/r.yaml" | tr '\n' ' ' | sed 's/ $//')"
[ "$logins" = pdns-pg-app ] && pass "each database login is read from Secret pdns-pg-app" || fail "database logins are read from '$logins', not pdns-pg-app alone: $NEXT"

echo "[bp-powerdns] D3: nothing of the shared instances"
n="$(grep -nE 'shared-pg|shared-data|pdns-database-secret' "$tmp/r.yaml" | head -3 || true)"
[ -s "$tmp/r.yaml" ] && [ -z "$n" ] && pass "the render names none of them" || fail "the render is empty or names a shared instance: $n. $NEXT"

[ "$FAIL" -eq 0 ] || { echo "[bp-powerdns] database-own-cluster: FAILED"; exit 1; }
echo "[bp-powerdns] database-own-cluster: all checks passed"
