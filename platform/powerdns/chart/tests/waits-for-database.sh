#!/usr/bin/env bash
# bp-powerdns — pdns_server waits for its database instead of crash-looping
# while the install converges (gate FND-G04: hw307, 19 Nov 2026, the
# Deployment started before `pdns-pg-rw` existed / accepted, 5 restarts in
# each Pod of region a, 2 in region b).
#
# Asserts on the rendered Deployment, and RUNS the rendered wait script with
# a file in the place of the connection to the database:
#   1. the powerdns Pod's first init container is wait-for-database;
#   2. it asks the Cluster's read-write Service (<cluster>-rw, port 5432),
#      the host CNPG writes into the <cluster>-app Secret the pdns container's
#      gpgsql backend reads; the gate itself reads no Secret;
#   3. its image and pull policy are those of the pdns container, so a node
#      that runs the server needs no registry to start it;
#   4. requests == limits, non-root, no privilege escalation;
#   5. run: refused, then "starting up" (57P03), then a request for a password
#      -> exit 0 on the third attempt, every refused attempt logged, and the
#      database is sent a startup packet with a user name; a refused login
#      counts as accepting, a connection closed without an answer does not;
#   6. run: never accepting within the budget -> exit 1, loud.
#
# Usage: tests/waits-for-database.sh [chart_dir]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi
helm template powerdns . --namespace powerdns --api-versions postgresql.cnpg.io/v1 > "$TMP/r.yaml"

pod='select(.kind == "Deployment" and .metadata.name == "powerdns") | .spec.template.spec'
[ "$(yq ea "$pod | .initContainers[0].name" "$TMP/r.yaml")" = "wait-for-database" ] || fail "the powerdns Pod's first init container is not wait-for-database"
gate="$pod | .initContainers[0]"

cluster='select(.kind == "Cluster" and .apiVersion == "postgresql.cnpg.io/v1")'
cluster_name="$(yq ea "$cluster | .metadata.name" "$TMP/r.yaml")"
[ -n "$cluster_name" ] || fail "no CNPG Cluster rendered"
# The pdns container's gpgsql backend reads its host from <cluster>-app; the
# CNPG operator writes <cluster>-rw there. The gate must ask that same host.
main_secrets="$(yq ea "$pod | .containers[0].env[].valueFrom.secretKeyRef.name" "$TMP/r.yaml" | sort -u)"
grep -qx "$cluster_name-app" <<<"$main_secrets" || fail "the pdns container does not read $cluster_name-app"
host="$(yq ea "$gate | .env[] | select(.name == \"PGHOST\") | .value" "$TMP/r.yaml")"
[ "$host" = "$cluster_name-rw" ] || fail "the gate waits for $host, want the Cluster's read-write Service $cluster_name-rw"
[ "$(yq ea "$gate | .env[] | select(.name == \"PGPORT\") | .value" "$TMP/r.yaml")" = "5432" ] || fail "PGPORT is not 5432"
[ "$(yq ea "$gate | [.env[] | select(.valueFrom.secretKeyRef)] | length" "$TMP/r.yaml")" = "0" ] || fail "the gate reads a Secret; it needs none"

server="$(yq ea "$pod | .containers[0] | .image + \" \" + .imagePullPolicy" "$TMP/r.yaml")"
[ "$(yq ea "$gate | .image + \" \" + .imagePullPolicy" "$TMP/r.yaml")" = "$server" ] || fail "wait-for-database does not run the image of the pdns container: $server"
[ "$(yq ea "$gate | (.resources.requests | to_json) == (.resources.limits | to_json)" "$TMP/r.yaml")" = "true" ] || fail "wait-for-database requests != limits"
[ "$(yq ea "$gate | .securityContext.runAsNonRoot" "$TMP/r.yaml")" = "true" ] || fail "wait-for-database may run as root"
[ "$(yq ea "$gate | .securityContext.allowPrivilegeEscalation" "$TMP/r.yaml")" = "false" ] || fail "wait-for-database allows privilege escalation"

# ── run the rendered script against a stand-in for the database ──────────
# The gate opens /dev/tcp/$PGHOST/$PGPORT, writes one packet and reads the
# answer. Here it opens the file $PEER, which holds as many bytes as the
# packet has, then the answer: what it writes lands on the first, what it
# reads is the second. The n-th attempt gets answer n of the run, the last one
# again after that; "refused" makes $PEER a directory, which bash cannot open.
# sleep and date share a fake clock, so a gate that never succeeds fails the
# test at once.
mkdir -p "$TMP/bin"
cat > "$TMP/bin/next" <<'STUB'
#!/bin/sh
n=$(cat "$STUB_COUNT" 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" > "$STUB_COUNT"
rm -rf "$PEER"
set -- $STUB_ANSWERS
while [ "$n" -gt 1 ] && [ "$#" -gt 1 ]; do shift; n=$((n - 1)); done
pad=.........................................
case "$1" in
  refused) mkdir "$PEER" ;;
  closed)  printf '%s' "$pad" > "$PEER" ;;
  password) printf '%sR\000\000\000\010\000\000\000\003' "$pad" > "$PEER" ;;
  starting) printf '%sE\000\000\000\100SFATAL\000VFATAL\000C57P03\000Mthe database system is starting up\000\000' "$pad" > "$PEER" ;;
  nologin)  printf '%sE\000\000\000\100SFATAL\000VFATAL\000C28000\000Mno entry for this host\000\000' "$pad" > "$PEER" ;;
esac
STUB
cat > "$TMP/bin/sleep" <<'STUB'
#!/bin/sh
t=$(cat "$STUB_CLOCK" 2>/dev/null || echo 0); echo $((t + $1)) > "$STUB_CLOCK"
next
STUB
cat > "$TMP/bin/date" <<'STUB'
#!/bin/sh
cat "$STUB_CLOCK" 2>/dev/null || echo 0
STUB
chmod +x "$TMP/bin/next" "$TMP/bin/sleep" "$TMP/bin/date"
[ "$(yq ea "$gate | .command[0]" "$TMP/r.yaml")" = "/bin/bash" ] || fail "the gate does not run bash: no other shell opens /dev/tcp"
yq ea "$gate | .command[2]" "$TMP/r.yaml" > "$TMP/gate.real"
[ "$(grep -cF '/dev/tcp/$PGHOST/$PGPORT' "$TMP/gate.real" || true)" = "1" ] || fail "the gate does not connect to PGHOST:PGPORT"
sed 's|/dev/tcp/$PGHOST/$PGPORT|$PEER|' "$TMP/gate.real" > "$TMP/gate.sh"

run_gate() { # answers, budget -> exit code
  rm -rf "$TMP/count" "$TMP/clock" "$TMP/peer"
  export PEER="$TMP/peer" STUB_ANSWERS="$1" STUB_COUNT="$TMP/count" STUB_CLOCK="$TMP/clock"
  PATH="$TMP/bin:$PATH" next
  PGHOST=pdns-pg-rw PGPORT=5432 WAIT_BUDGET_SECONDS="$2" PATH="$TMP/bin:$PATH" \
    bash "$TMP/gate.sh" > "$TMP/out" 2> "$TMP/err"
}

run_gate "refused starting password" 900 || fail "the database accepted on the 3rd attempt but the gate exited non-zero: $(cat "$TMP/err")"
[ "$(cat "$TMP/count")" = "3" ] || fail "the database was asked $(cat "$TMP/count") times, want 3"
[ "$(grep -c 'waiting for database pdns-pg-rw:5432' "$TMP/out")" = "2" ] || fail "each refused attempt is not logged: $(cat "$TMP/out")"
grep -q 'accepts connections' "$TMP/out" || fail "success is not logged"
# The startup packet: its length (41), protocol 3.0, user and database.
printf '\000\000\000\051\000\003\000\000user\000postgres\000database\000postgres\000\000' > "$TMP/packet"
head -c 41 "$TMP/peer" | cmp -s - "$TMP/packet" || fail "the database was not sent the startup packet: $(head -c 41 "$TMP/peer" | od -c)"

run_gate "nologin" 900 || fail "a refused login is an answer of a database that accepts connections, but the gate exited non-zero"
if run_gate "closed" 1; then fail "the gate exited 0 on a connection closed without an answer"; fi
if run_gate "refused" 1; then fail "the gate exited 0 although the database never accepted"; fi
grep -q 'did not accept connections within 1s' "$TMP/err" || fail "an exhausted budget is not reported: $(cat "$TMP/err")"

echo "PASS: powerdns waits for pdns-pg (bounded, logged) before pdns_server starts"
