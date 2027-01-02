#!/usr/bin/env bash
# bp-cnpg-pair — the database engine of OpenBao across the pair's regions
# (SEC-291): templates/openbao-db-engine.yaml, cnpg-pair.dbManagedRoles and
# cnpg-pair.openbaoIngress.
#
# The pair of regions hw-a-rtz-prod (member <fullname>-primary) and
# hw-b-rtz-prod (member <fullname>-replica) under the openova.topology
# contract, one static entry (service account app, database app, role
# app_user, setRole app) and one dynamic entry (service account reports,
# mode ro):
#
#   E1  without an entry nothing of the engine renders, in both regions and
#       with or without the contract: no binder object, no roles in managed,
#       no OpenBao rule in a NetworkPolicy;
#   E2  region a, primary a: the binder of member <fullname>-primary with the
#       regions name <fullname>, self a, primary a, peer b; the Job, the copy
#       and the reaper; the ConfigMap <member>-openbao-db-ca, the mirror of
#       the listener CA they trust (SEC-330, secrets-lib openova.dbBinder);
#       the member declares app_user (login, member of app,
#       no passwordSecret); its NetworkPolicy admits the OpenBao server pods
#       on 5432;
#   E3  region b, primary a: member <fullname>-replica declares app_user too
#       and admits OpenBao; the rotator and the view of b (primary a) with
#       their CA mirror <member>-openbao-db-ca; no Job, no copy, no reaper;
#   E4  the switch both ways: primary b moves the Job, the copy and the
#       reaper to region b (member <fullname>-replica) and out of region a,
#       primary a moves them back; the copy's key is the same in all;
#   E5  an entry without the contract fails the render with its message.
#
# Tools: helm, yq (v4.44.3: plain selections, one document at a time).
set -euo pipefail
export LC_ALL=C
CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
if ! ls charts/secrets-lib-*.tgz >/dev/null 2>&1; then bash ../../../scripts/helm-dep.sh build . >/dev/null; fi
FAIL=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }
one() { yq e "$2" "$1" | grep -v -x -e '---' -e '' || true; }

A=hw-a-rtz-prod
B=hw-b-rtz-prod
F=cnpg-pair-bp-cnpg-pair
D=(--set cnpgPair.enabled=true --set cnpgPair.image.tag=16.3-23 --set "cnpgPair.primary.region=$A" --set "cnpgPair.replica.region=$B" --set cnpgPair.clusterMesh.enabled=true)
E=(--set-json 'cnpgPair.databaseCredentials={"static":[{"serviceAccount":"app","database":"app","role":"app_user","setRole":"app"}],"dynamic":[{"serviceAccount":"reports","database":"app","mode":"ro"}]}')
T() { echo "--set openova.topology.mode=active-hot-standby --set openova.topology.self=$1 --set openova.topology.primary=$2 --set openova.topology.peers={$3}"; }
r() {  # $1 out, then helm args
  local out="$1"; shift
  helm template cnpg-pair . --namespace cnpg "$@" > "$TMP/$out.yaml" 2> "$TMP/$out.err" || { echo "render $out failed: $(tail -n 1 "$TMP/$out.err")" >&2; exit 1; }
}
# shellcheck disable=SC2046
{
r none-a "${D[@]}" $(T $A $A $B)
r none-b "${D[@]}" $(T $B $A $A)
r none-legacy "${D[@]}"
r a "${D[@]}" $(T $A $A $B) "${E[@]}"
r b "${D[@]}" $(T $B $A $A) "${E[@]}"
r a-after "${D[@]}" $(T $A $B $B) "${E[@]}"
r b-after "${D[@]}" $(T $B $B $A) "${E[@]}"
r a-back "${D[@]}" $(T $A $A $B) "${E[@]}"
}
# The function test is a Job too, and no object of the engine.
engine='select((.metadata.name | test("-function-test$") | not) and (.kind == "Job" or .kind == "CronJob" or .kind == "PushSecret" or .kind == "Fake" or .kind == "VaultDynamicSecret" or (.metadata.name | test("openbao-db")))) | .kind + " " + .metadata.name'
roles() { one "$1" "select(.kind == \"Cluster\") | .metadata.name + \" \" + ((.spec.managed.roles // []) | to_json(0))"; }
baoRule() { one "$1" "select(.kind == \"NetworkPolicy\" and .metadata.name == \"$2\") | .spec.ingress[] | select(.from[0].namespaceSelector.matchLabels[\"kubernetes.io/metadata.name\"] == \"openbao\") | (.from[0].podSelector.matchLabels | to_json(0)) + \" \" + (.ports | to_json(0))"; }
envs() { one "$1" "select(.kind == \"$2\" and (.metadata.name | test(\"$3\"))) | $4 | map(select(.name == \"DB_CLUSTER\" or .name == \"SELF_REGION\" or .name == \"PRIMARY_REGION\" or .name == \"PEER_REGIONS\" or .name == \"PAIR_NAME\")) | map(.name + \"=\" + .value) | join(\",\")"; }
JOBENV='.spec.template.spec.containers[0].env'
CJENV='.spec.jobTemplate.spec.template.spec.containers[0].env'

# E1
e1=0
for f in none-a none-b none-legacy; do
  [ -z "$(one "$TMP/$f.yaml" "$engine")" ] || e1=1
  [ "$(roles "$TMP/$f.yaml" | grep -c -v ' \[\]$' || true)" = 0 ] || e1=1
  [ "$(grep -c -F 'openbao' "$TMP/$f.yaml" || true)" = 0 ] || e1=1
done
[ "$e1" = 0 ] && pass "E1 without an entry nothing of the engine renders, with and without the contract" || fail "E1 an object of the engine renders without an entry"

# E2
RULE='{"app.kubernetes.io/name":"openbao","component":"server"} [{"port":5432,"protocol":"TCP"}]'
ROLE='[{"name":"app_user","ensure":"present","login":true,"inRoles":["app"]}]'
ids_a="$(one "$TMP/a.yaml" "$engine" | sed -E 's/-[0-9a-f]{10}$/-H/' | sort | tr '\n' ';')"
if [ "$ids_a" = "ConfigMap $F-primary-openbao-db-ca;ConfigMap $F-primary-openbao-db-roles;ConfigMap openbao-db-bind-H;ConfigMap openbao-db-reap-H;ConfigMap openbao-db-rotate-H;CronJob openbao-db-reap-H;CronJob openbao-db-rotate-H;Fake $F-db-region-readers;Fake $F-db-region-view;Job openbao-db-bind-H;PushSecret $F-db-copy-H;PushSecret $F-db-region-readers;PushSecret $F-db-region-view;Role cnpg-pair-openbao-db-binder;RoleBinding cnpg-pair-openbao-db-binder;ServiceAccount cnpg-pair-openbao-db-binder;VaultDynamicSecret $F-db-copy-H;" ] \
  && [ "$(envs "$TMP/a.yaml" Job openbao-db-bind "$JOBENV")" = "DB_CLUSTER=$F-primary" ] \
  && [ "$(envs "$TMP/a.yaml" CronJob openbao-db-rotate "$CJENV")" = "PAIR_NAME=$F,SELF_REGION=$A,PRIMARY_REGION=$A,PEER_REGIONS=$B,DB_CLUSTER=$F-primary" ] \
  && [ "$(roles "$TMP/a.yaml")" = "$F-primary $ROLE" ] \
  && [ "$(baoRule "$TMP/a.yaml" "$F-allow-replication-to-primary")" = "$RULE" ]; then
  pass "E2 region a, primary a: the binder of $F-primary with the Job, the copy and the reaper; app_user declared; OpenBao admitted on 5432"
else fail "E2 region a: $ids_a / $(envs "$TMP/a.yaml" CronJob openbao-db-rotate "$CJENV") / $(roles "$TMP/a.yaml") / $(baoRule "$TMP/a.yaml" "$F-allow-replication-to-primary")"; fi

# E3
ids_b="$(one "$TMP/b.yaml" "$engine" | sed -E 's/-[0-9a-f]{10}$/-H/' | sort | tr '\n' ';')"
if [ "$ids_b" = "ConfigMap $F-replica-openbao-db-ca;ConfigMap $F-replica-openbao-db-roles;ConfigMap openbao-db-rotate-H;CronJob openbao-db-rotate-H;Fake $F-db-region-readers;Fake $F-db-region-view;PushSecret $F-db-region-readers;PushSecret $F-db-region-view;Role cnpg-pair-openbao-db-binder;RoleBinding cnpg-pair-openbao-db-binder;ServiceAccount cnpg-pair-openbao-db-binder;" ] \
  && [ "$(envs "$TMP/b.yaml" CronJob openbao-db-rotate "$CJENV")" = "PAIR_NAME=$F,SELF_REGION=$B,PRIMARY_REGION=$A,PEER_REGIONS=$A,DB_CLUSTER=$F-replica" ] \
  && [ "$(one "$TMP/b.yaml" 'select(.kind == "Fake" and (.metadata.name | test("-db-region-view$"))) | .spec.data.primary')" = "$A" ] \
  && [ "$(roles "$TMP/b.yaml")" = "$F-replica $ROLE" ] \
  && [ "$(baoRule "$TMP/b.yaml" "$F-allow-probe-to-replica")" = "$RULE" ]; then
  pass "E3 region b, primary a: $F-replica declares app_user and admits OpenBao; the rotator and the view; no Job, copy or reaper"
else fail "E3 region b: $ids_b / $(envs "$TMP/b.yaml" CronJob openbao-db-rotate "$CJENV") / $(roles "$TMP/b.yaml")"; fi

# E4
key() { one "$1" 'select(.kind == "PushSecret" and (.metadata.name | test("db-copy"))) | .spec.dataTo[0].remoteKey'; }
e4=0
[ "$(envs "$TMP/b-after.yaml" Job openbao-db-bind "$JOBENV")" = "DB_CLUSTER=$F-replica" ] || e4=1
[ "$(key "$TMP/b-after.yaml")" = "openova/apps/cnpg/db.static/cnpg/app/app" ] || e4=1
[ "$(key "$TMP/a.yaml")" = "openova/apps/cnpg/db.static/cnpg/app/app" ] || e4=1
[ "$(one "$TMP/b-after.yaml" "$engine" | grep -c -E '^(Job openbao-db-bind|CronJob openbao-db-reap|PushSecret .*-db-copy-)' || true)" = 3 ] || e4=1
[ "$(one "$TMP/a-after.yaml" "$engine" | grep -c -E '^(Job openbao-db-bind|CronJob openbao-db-reap|PushSecret .*-db-copy-)' || true)" = 0 ] || e4=1
[ "$(one "$TMP/a-after.yaml" 'select(.kind == "Fake" and (.metadata.name | test("-db-region-view$"))) | .spec.data.primary')" = "$B" ] || e4=1
cmp -s "$TMP/a.yaml" "$TMP/a-back.yaml" || e4=1
[ "$e4" = 0 ] && pass "E4 the switch to b and back moves the Job, the copy and the reaper with the primary; the copy's key stays" || fail "E4 the switch"

# E5
if helm template cnpg-pair . --namespace cnpg "${D[@]}" "${E[@]}" > "$TMP/e5.yaml" 2> "$TMP/e5.err"; then fail "E5 an entry without the contract rendered"
elif grep -q -F 'cnpgPair.databaseCredentials needs the openova.topology contract' "$TMP/e5.err"; then pass "E5 an entry without the contract is refused with its message"
else fail "E5 $(tail -n 1 "$TMP/e5.err")"; fi

if [ "$FAIL" = 0 ]; then echo "PASS: bp-cnpg-pair database engine across regions"; else echo "FAIL: bp-cnpg-pair database engine across regions"; exit 1; fi
