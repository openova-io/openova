#!/usr/bin/env bash
# bp-postgres — the database engine of OpenBao across regions (SEC-291):
# templates/openbao-db-bind-job.yaml and the static roles of cluster.yaml.
#
# Instance shared-pg in namespace shared-data, one static entry (service
# account app, database app, role app_user, setRole app) and one dynamic
# entry (service account reports, mode ro):
#
#   G1  without an entry nothing of the engine renders; in one region an entry
#       renders the binder of one region (no rotator, no view, no copy) and
#       cluster.yaml declares app_user (login, member of app, no
#       passwordSecret) beside the owners;
#   G2  without the contract (the shape of slot 16a), regions ra and rb of
#       secretRegions: the primary side of ra is the owner (binder of
#       shared-pg, the copy, the reaper; its view names ra), and once demoted
#       it is not (its view names rb); the replica side is not the owner
#       (binder of shared-pg-replica, view rb names ra) until it is promoted;
#       the switch both ways moves only the owner's objects;
#   G3  with the contract (the shape of slots 16c and 16d): openova.topology's
#       primary decides, in both regions and across the switch both ways;
#   G4  without the contract, an entry with no peer in secretRegions fails
#       the render with its message.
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

cat > "$TMP/base.yaml" <<'YAML'
instance: {name: shared-pg, namespace: shared-data}
databases:
  - {name: app, owner: app}
YAML
cat > "$TMP/entries.yaml" <<'YAML'
databaseCredentials:
  static:
    - {serviceAccount: app, database: app, role: app_user, setRole: app}
  dynamic:
    - {serviceAccount: reports, database: app, mode: ro}
YAML
H=(--namespace shared-data --api-versions postgresql.cnpg.io/v1 -f "$TMP/base.yaml")
L=(--set topology.crossRegion=true --set topology.primary.region=ha --set topology.replica.region=hb --set secretRegions.selfRegion=ra --set-string 'secretRegions.regions=["ra"\,"rb"]')
r() { local out="$1"; shift; helm template shared-pg . "${H[@]}" "$@" > "$TMP/$out.yaml" 2> "$TMP/$out.err" || { echo "render $out failed: $(tail -n 1 "$TMP/$out.err")" >&2; exit 1; }; }
engine='select((.metadata.name | test("openbao-db|-db-copy-|-db-region-view"))) | .kind + " " + .metadata.name'
owned='^(Job openbao-db-bind-|CronJob openbao-db-reap-|PushSecret shared-pg-db-copy-)'
ids() { one "$1" "$engine" | sed -E 's/-[0-9a-f]{10}$/-H/' | sort | tr '\n' ';'; }
cj() { one "$1" 'select(.kind == "CronJob" and (.metadata.name | test("openbao-db-rotate"))) | .spec.jobTemplate.spec.template.spec.containers[0].env | map(select(.name == "DB_CLUSTER" or .name == "SELF_REGION" or .name == "PRIMARY_REGION" or .name == "PEER_REGIONS" or .name == "PAIR_NAME")) | map(.name + "=" + .value) | join(",")'; }
view() { one "$1" 'select(.kind == "Fake" and (.metadata.name | test("-db-region-view$"))) | .spec.data.primary'; }
owner() { one "$1" "$engine" | grep -c -E "$owned" || true; }

# G1
r none
r none-pair "${L[@]}"
r single -f "$TMP/entries.yaml"
g1=0
[ -z "$(one "$TMP/none.yaml" "$engine")" ] && [ -z "$(one "$TMP/none-pair.yaml" "$engine")" ] || g1=1
[ "$(ids "$TMP/single.yaml")" = "ConfigMap openbao-db-bind-H;ConfigMap openbao-db-rotate-H;ConfigMap shared-pg-openbao-db-ca;ConfigMap shared-pg-openbao-db-roles;CronJob openbao-db-rotate-H;Job openbao-db-bind-H;Role shared-pg-openbao-db-binder;RoleBinding shared-pg-openbao-db-binder;ServiceAccount shared-pg-openbao-db-binder;" ] || g1=1
[ "$(one "$TMP/single.yaml" 'select(.kind == "Cluster" and .metadata.name == "shared-pg") | .spec.managed.roles | map(.name + ":" + (.login | tostring) + ":" + ((.inRoles // []) | join(",")) + ":" + (.passwordSecret.name // "-")) | join(" ")')" = "app:true::shared-pg-app app_user:true:app:-" ] || g1=1
[ "$g1" = 0 ] && pass "G1 nothing without an entry; one region renders the binder of one region and the rotator of its two logins, and the Cluster declares app_user without a password Secret beside the owner" \
  || fail "G1 $(ids "$TMP/single.yaml") / $(one "$TMP/single.yaml" 'select(.kind == "Cluster") | .metadata.name + " " + (.spec.managed.roles | to_json(0))')"

# G2: the side and the failover values.
r p "${L[@]}" --set topology.side=primary -f "$TMP/entries.yaml"
r p-demoted "${L[@]}" --set topology.side=primary --set topology.demoted=true -f "$TMP/entries.yaml"
r s "${L[@]}" --set topology.side=replica --set secretRegions.selfRegion=rb -f "$TMP/entries.yaml"
r s-promoted "${L[@]}" --set topology.side=replica --set topology.promoted=true --set secretRegions.selfRegion=rb -f "$TMP/entries.yaml"
g2=0
[ "$(owner "$TMP/p.yaml")" = 3 ] && [ "$(cj "$TMP/p.yaml")" = "PAIR_NAME=shared-pg,SELF_REGION=ra,PRIMARY_REGION=ra,PEER_REGIONS=rb,DB_CLUSTER=shared-pg" ] && [ "$(view "$TMP/p.yaml")" = ra ] || g2=1
[ "$(owner "$TMP/p-demoted.yaml")" = 0 ] && [ "$(cj "$TMP/p-demoted.yaml")" = "PAIR_NAME=shared-pg,SELF_REGION=ra,PRIMARY_REGION=rb,PEER_REGIONS=rb,DB_CLUSTER=shared-pg" ] && [ "$(view "$TMP/p-demoted.yaml")" = rb ] || g2=1
[ "$(owner "$TMP/s.yaml")" = 0 ] && [ "$(cj "$TMP/s.yaml")" = "PAIR_NAME=shared-pg,SELF_REGION=rb,PRIMARY_REGION=ra,PEER_REGIONS=ra,DB_CLUSTER=shared-pg-replica" ] && [ "$(view "$TMP/s.yaml")" = ra ] || g2=1
[ "$(owner "$TMP/s-promoted.yaml")" = 3 ] && [ "$(cj "$TMP/s-promoted.yaml")" = "PAIR_NAME=shared-pg,SELF_REGION=rb,PRIMARY_REGION=rb,PEER_REGIONS=ra,DB_CLUSTER=shared-pg-replica" ] && [ "$(view "$TMP/s-promoted.yaml")" = rb ] || g2=1
[ "$g2" = 0 ] && pass "G2 without the contract the side and the failover values decide: ra owns, demoted it does not; rb does not, promoted it does" \
  || fail "G2 $(owner "$TMP/p.yaml")/$(owner "$TMP/p-demoted.yaml")/$(owner "$TMP/s.yaml")/$(owner "$TMP/s-promoted.yaml") $(cj "$TMP/s.yaml")"

# G3: the contract.
C=(--set topology.crossRegion=true --set topology.primary.region=ha --set topology.replica.region=hb --set openova.topology.mode=active-hot-standby)
T() { echo "--set openova.topology.self=$1 --set openova.topology.primary=$2 --set openova.topology.peers={$3}"; }
# shellcheck disable=SC2046
{
r ca "${C[@]}" $(T ha ha hb) -f "$TMP/entries.yaml"
r cb "${C[@]}" $(T hb ha ha) -f "$TMP/entries.yaml"
r ca-after "${C[@]}" $(T ha hb hb) -f "$TMP/entries.yaml"
r cb-after "${C[@]}" $(T hb hb ha) -f "$TMP/entries.yaml"
r ca-back "${C[@]}" $(T ha ha hb) -f "$TMP/entries.yaml"
}
g3=0
[ "$(owner "$TMP/ca.yaml")" = 3 ] && [ "$(cj "$TMP/ca.yaml")" = "PAIR_NAME=shared-pg,SELF_REGION=ha,PRIMARY_REGION=ha,PEER_REGIONS=hb,DB_CLUSTER=shared-pg" ] || g3=1
[ "$(owner "$TMP/cb.yaml")" = 0 ] && [ "$(cj "$TMP/cb.yaml")" = "PAIR_NAME=shared-pg,SELF_REGION=hb,PRIMARY_REGION=ha,PEER_REGIONS=ha,DB_CLUSTER=shared-pg-replica" ] || g3=1
[ "$(owner "$TMP/ca-after.yaml")" = 0 ] && [ "$(view "$TMP/ca-after.yaml")" = hb ] || g3=1
[ "$(owner "$TMP/cb-after.yaml")" = 3 ] && [ "$(cj "$TMP/cb-after.yaml")" = "PAIR_NAME=shared-pg,SELF_REGION=hb,PRIMARY_REGION=hb,PEER_REGIONS=ha,DB_CLUSTER=shared-pg-replica" ] || g3=1
cmp -s "$TMP/ca.yaml" "$TMP/ca-back.yaml" || g3=1
[ "$g3" = 0 ] && pass "G3 with the contract openova.topology's primary decides, in both regions and across the switch both ways" \
  || fail "G3 $(owner "$TMP/ca.yaml")/$(owner "$TMP/cb.yaml")/$(owner "$TMP/ca-after.yaml")/$(owner "$TMP/cb-after.yaml") $(cj "$TMP/cb-after.yaml")"

# G4
if helm template shared-pg . "${H[@]}" --set topology.crossRegion=true -f "$TMP/entries.yaml" > "$TMP/g4.yaml" 2> "$TMP/g4.err"; then fail "G4 an entry without a peer rendered"
elif grep -q -F 'databaseCredentials across regions needs secretRegions with this region ("") and exactly one peer' "$TMP/g4.err"; then pass "G4 an entry across regions without a peer is refused with its message"
else fail "G4 $(tail -n 1 "$TMP/g4.err")"; fi

if [ "$FAIL" = 0 ]; then echo "PASS: bp-postgres database engine across regions"; else echo "FAIL: bp-postgres database engine across regions"; exit 1; fi
