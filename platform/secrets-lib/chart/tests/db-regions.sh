#!/usr/bin/env bash
# secrets-lib — the database engine across regions (SEC-291; spike SEC-280,
# points 6 and 7): openova.dbBinder with regions, openova.dbCredentials.
#
# A fixture chart uses the library through a file dependency and renders
# release fx in namespace acme, Cluster app-db, the database's name across
# regions app, one static entry (service account app, database appdb, role
# app_user, setRole appdb_owner) and one dynamic entry (service account
# reports, mode ro), in region a or b of the pair a/b:
#
#   R1  no regions, regions {} and regions without a peer render byte for
#       byte as one region: the rotator (SOV-664), no view, copy or reaper;
#   R2  region a, primary a (the owner): the binder Job, the view and the
#       readers' report of a, the copy of the static role (generator and
#       PushSecret, user name and password in one version), the rotator and
#       the reaper, each with exactly the fields below;
#   R3  region b, primary a: no binder Job, no copy, no reaper; the view of b
#       names a; the readers' report; the rotator;
#   R4  the switch in both directions (a, then b, then a again): only the
#       owner's objects move; the roles ConfigMap, the view's key of each
#       region, the copy's key and the rotator are the same in every render;
#   R5  the binder's script, run (sh) with stand-ins for the primary instance
#       (kubectl) and OpenBao (curl) that keep the body of every write: across
#       regions it writes no static role, and the connection it writes
#       (db/config, where OpenBao's PostgreSQL plugin reads username_template;
#       a role has no such field) names users dbe-<its region's mark>-..., in
#       region a and after the switch in region b; the dynamic role carries no
#       name template; one region as before;
#   R6  each refused regions input fails the render with its message;
#   R7  the test consumer (openova.dbCredentials) reads the copy at the same
#       path in both regions and across the switch both ways; one region
#       reads db/static-creds; a dynamic user is refused outside the primary
#       region with its sentence and read in it; a bad mode is refused.
#
# Then the rotator's script runs (sh) with stand-ins for OpenBao (curl), the
# API (kubectl) and the clock (date):
#
#   S1  every combination of this region's view (itself or not), the peer's
#       view (this region, the other, none), the age of that view (a day, or
#       300 s: a take-over waits 900 s), the static role here (there or not),
#       the copies (current, behind, write failed) and the age of the last
#       change (due or not), 144 cells, gives the decided state and only its
#       calls, and never a password on the login the copy names; with two
#       peers the newest view decides the take-over;
#   S2  a role with OpenBao's 720h timer gets the timer of ten years first;
#   S3  the fake clock: after a change no second one starts while the copies
#       are behind or a write failed, even 31 days later, and starts once they
#       hold it, with the other login; the worst case from a change to a pod's
#       file, from the rendered refresh (1m) and the CSI poll (3600 s of
#       platform/secrets-store-csi), is 3660 s, the number the template
#       states;
#   S4  two regions over a switch both ways and a failover with the old
#       primary gone: at no step do two stores change the role, a store
#       changes it only when both views name its region, no change sets the
#       login the copy names, and at most one store holds the static role
#       after each step's runs; each take-over waits until the view naming the
#       new owner is 900 s old;
#   S5  a failed OpenBao call: the status names it, the run exits 1;
#   S7  a second region is switched on (SOV-653): the role that one region
#       made (OpenBao's 720h timer) lives through the ticks before the peer's
#       first view, through that view, and through a rollback to one region
#       and a second switch-on, and its password is never set again;
#   S8  the lock: a run that finds another one's lock, or loses the race for
#       it, calls OpenBao not once;
#   S6  the reaper: every combination of name form, mark, validity and
#       dependencies, 24 cells, drops only a user of another region's mark
#       whose validity passed and that owns nothing; a standby and a missing
#       primary drop nothing; its statement checks again and never cascades.
#
# The same scripts against a real PostgreSQL and real OpenBao servers, with
# logins opened all the while: tests/db-turns-live.sh.
#
# Every expected value is written here, not read from the render under test.
# Tools: helm, yq (v4.44.3: plain selections, one document at a time), jq,
# sh, diff, sha256sum.
set -euo pipefail
export LC_ALL=C

LIB="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CSI_VALUES="$LIB/../../secrets-store-csi/chart/values.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }

FX="$TMP/fx"
mkdir -p "$FX/templates"
printf 'apiVersion: v2\nname: fx\nversion: 0.1.0\ndependencies:\n  - name: secrets-lib\n    version: 0.1.0\n    repository: "file://%s"\n' "$LIB" > "$FX/Chart.yaml"
cat > "$FX/templates/all.yaml" <<'EOF'
{{- if hasKey .Values "regions" }}
{{- include "openova.dbBinder" (dict "ctx" . "cluster" .Values.cluster "static" .Values.static "dynamic" .Values.dynamic "regions" .Values.regions) }}
{{- else }}
{{- include "openova.dbBinder" (dict "ctx" . "cluster" .Values.cluster "static" .Values.static "dynamic" .Values.dynamic) }}
{{- end }}
{{- with .Values.consumer }}
{{- include "openova.dbCredentials" (dict "ctx" $ "name" "app-db" "serviceAccount" .serviceAccount "database" .database "mode" .mode "regions" $.Values.regions) }}
{{- end }}
EOF
cat > "$FX/values.yaml" <<'EOF'
cluster: app-db
static:
  - {serviceAccount: app, database: appdb, role: app_user, setRole: appdb_owner}
dynamic:
  - {serviceAccount: reports, database: appdb, mode: ro}
EOF
helm dependency build "$FX" >/dev/null
render() { helm template fx "$FX" --namespace acme "$@"; }
reg() { printf '{"name":"app","self":"%s","primary":"%s","peers":["%s"]}' "$1" "$2" "$3"; }
one() { yq e "$2" "$1" | grep -v -x -e '---' -e '' || true; }  # one answer per document
ids() { one "$1" '.kind + " " + .metadata.name' | sort; }

render > "$TMP/single.yaml"
render --set-json 'regions={}' > "$TMP/empty.yaml"
render --set-json 'regions={"name":"app","self":"a","primary":"a","peers":[]}' > "$TMP/nopeer.yaml"
render --set-json "regions=$(reg a a b)" > "$TMP/a.yaml"
render --set-json "regions=$(reg b a a)" > "$TMP/b.yaml"
render --set-json "regions=$(reg a b b)" > "$TMP/a-after.yaml"
render --set-json "regions=$(reg b b a)" > "$TMP/b-after.yaml"

# R1
if cmp -s "$TMP/single.yaml" "$TMP/empty.yaml" && cmp -s "$TMP/single.yaml" "$TMP/nopeer.yaml" \
  && [ "$(grep -c -E '^  name: .*(openbao-db-reap|db-region-|db-copy)|"username_template"|^kind: (PushSecret|Fake|VaultDynamicSecret)$' "$TMP/single.yaml" || true)" = 0 ] \
  && [ "$(one "$TMP/single.yaml" 'select(.kind == "CronJob") | .metadata.name')" = "openbao-db-rotate-$(printf '%s' 'acme|app-db' | sha256sum | cut -c1-10)" ] \
  && [ "$(one "$TMP/single.yaml" 'select(.kind == "CronJob") | .spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "PEER_REGIONS" or .name == "WAIT_REGIONS" or .name == "STATUS_NAME") | .value' | tr '\n' ';')" = "app-db-openbao-db-rotation;" ]; then
  pass "R1 no regions, regions {} and regions without a peer render as one region: the rotator, nothing of the regions"
else fail "R1 one region differs or renders an object of the regions"; fi

# R2
COPY=app-db-copy-$(printf '%s' acme.app.appdb | sha256sum | cut -c1-10)
BASE=$(printf '%s' 'acme|app' | sha256sum | cut -c1-10)
want_a="ConfigMap app-db-openbao-db-ca
ConfigMap app-db-openbao-db-roles
ConfigMap openbao-db-bind-HASH
ConfigMap openbao-db-reap-$BASE
ConfigMap openbao-db-rotate-$BASE
CronJob openbao-db-reap-$BASE
CronJob openbao-db-rotate-$BASE
Fake app-db-region-readers
Fake app-db-region-view
Job openbao-db-bind-HASH
PushSecret $COPY
PushSecret app-db-region-readers
PushSecret app-db-region-view
Role fx-openbao-db-binder
RoleBinding fx-openbao-db-binder
ServiceAccount fx-openbao-db-binder
VaultDynamicSecret $COPY"
got_a="$(ids "$TMP/a.yaml" | sed -E 's/openbao-db-bind-[0-9a-f]{10}$/openbao-db-bind-HASH/' | sort)"
if [ "$got_a" = "$(printf '%s\n' "$want_a" | sort)" ]; then pass "R2 region a, primary a: exactly the binder, the view, the copy, the rotator and the reaper"
else fail "R2 objects of the owner region: $(printf '%s' "$got_a" | tr '\n' ';')"; fi
ps() { one "$1" "select(.kind == \"PushSecret\" and .metadata.name == \"$2\") | .spec | [.refreshInterval, .updatePolicy, .deletionPolicy, (.secretStoreRefs | map(.kind + \"/\" + .name) | join(\",\")), .selector.generatorRef.kind + \"/\" + .selector.generatorRef.name, ((.data // []) | map(.match.secretKey + \">\" + .match.remoteRef.remoteKey + \"#\" + .match.remoteRef.property) | join(\",\")), ((.dataTo // []) | map(.storeRef.kind + \"/\" + .storeRef.name + \":\" + .match.regexp + \">\" + .remoteKey) | join(\",\"))] | join(\" \")" | sed 's/ *$//;s/  */ /g'; }
K=openova/apps/acme/db.static/acme/app/appdb
both() { printf 'ClusterSecretStore/vault-region1:^(username|password)$>%s,ClusterSecretStore/vault-%s:^(username|password)$>%s' "$K" "$1" "$K"; }
view() { one "$1" 'select(.kind == "Fake" and .metadata.name == "app-db-region-view") | .spec.data.primary'; }
[ "$(ps "$TMP/a.yaml" "$COPY")" = "1m Replace None ClusterSecretStore/vault-region1,ClusterSecretStore/vault-b VaultDynamicSecret/$COPY $(both b)" ] \
  && pass "R2 the copy's PushSecret writes username and password in one version at $K into vault-region1 and vault-b, every minute, replacing, never deleting" \
  || fail "R2 copy PushSecret: $(ps "$TMP/a.yaml" "$COPY")"
gen="$(one "$TMP/a.yaml" "select(.kind == \"VaultDynamicSecret\") | .spec | [.method, .path, .resultType, .provider.server, .provider.auth.kubernetes.mountPath, .provider.auth.kubernetes.role, .provider.auth.kubernetes.serviceAccountRef.name, (.provider.auth.kubernetes.serviceAccountRef.audiences | join(\",\"))] | join(\" \")")"
[ "$gen" = "GET db/static-creds/acme.app.appdb Data https://openbao.openbao.svc.cluster.local:8202 kubernetes workload app openbao" ] \
  && pass "R2 the copy's generator reads db/static-creds/acme.app.appdb of this region's store as service account app, audience openbao" \
  || fail "R2 generator: $gen"
[ "$(ps "$TMP/a.yaml" app-db-region-view)" = "1m Replace None ClusterSecretStore/vault-region1,ClusterSecretStore/vault-b Fake/app-db-region-view primary>openova/apps/acme/db.regions/app/a#primary" ] \
  && [ "$(view "$TMP/a.yaml")" = a ] \
  && pass "R2 the view of region a, primary a, is written at openova/apps/acme/db.regions/app/a into both stores" \
  || fail "R2 view: $(ps "$TMP/a.yaml" app-db-region-view) $(view "$TMP/a.yaml")"
[ "$(ps "$TMP/a.yaml" app-db-region-readers)" = "1m Replace None ClusterSecretStore/vault-region1,ClusterSecretStore/vault-b Fake/app-db-region-readers readers>openova/apps/acme/db.regions/app/a/readers#readers" ] \
  && [ "$(one "$TMP/a.yaml" 'select(.kind == "Fake" and .metadata.name == "app-db-region-readers") | .spec.data.readers + " " + .metadata.annotations["helm.toolkit.fluxcd.io/driftDetection"]')" = "0 disabled" ] \
  && pass "R2 the report of region a's readers is written at openova/apps/acme/db.regions/app/a/readers into both stores, and Flux leaves its value to the rotator" \
  || fail "R2 readers: $(ps "$TMP/a.yaml" app-db-region-readers)"
cj() { one "$1" "select(.kind == \"CronJob\" and .metadata.name == \"$2\") | .spec | [.schedule, .concurrencyPolicy, .jobTemplate.metadata.labels[\"app.kubernetes.io/managed-by\"], (.jobTemplate.spec.backoffLimit | tostring), .jobTemplate.spec.template.spec.serviceAccountName, (.jobTemplate.spec.template.spec.containers[0].env | map(.name + \"=\" + .value) | join(\",\")), (.jobTemplate.spec.template.spec.volumes | map(.name) | join(\",\"))] | join(\" \")"; }
ENV_COMMON="KUBE_API=https://kubernetes.default.svc,KUBE_DIR=/var/run/secrets/openova-db-bind-kube,DB_NAMESPACE=acme,DB_CLUSTER=app-db,ROLES_DIR=/etc/openbao-db-bind/roles,WORK_DIR=/work,HOME=/work,KUBECACHEDIR=/cache"
want_rot="*/10 * * * * Forbid flux 0 fx-openbao-db-binder BAO_ADDR=https://openbao.openbao.svc.cluster.local:8202,BAO_CACERT=/etc/openbao-listener/ca.crt,BAO_K8S_AUTH_PATH=kubernetes,BAO_ROLE=db-binder,JWT_FILE=/var/run/secrets/openova-db-bind/jwt,PAIR_NAME=app,SELF_REGION=a,PRIMARY_REGION=a,PEER_REGIONS=b,WAIT_REGIONS=,ROTATE_EVERY=2592000,CHANGE_WORD=,STATUS_NAME=app-openbao-db-rotation,$ENV_COMMON script,roles,jwt,kube,work,cache,openbao-ca"
[ "$(cj "$TMP/a.yaml" "openbao-db-rotate-$BASE")" = "$want_rot" ] && pass "R2 the rotator runs every 10 minutes as the binder's identity with exactly its environment, its Jobs labelled managed by Flux" \
  || fail "R2 rotator: $(cj "$TMP/a.yaml" "openbao-db-rotate-$BASE")"
MARK_A=$(printf '%s' a | sha256sum | cut -c1-6)
MARK_B=$(printf '%s' b | sha256sum | cut -c1-6)
[ "$(cj "$TMP/a.yaml" "openbao-db-reap-$BASE")" = "41 * * * * Forbid flux 0 fx-openbao-db-binder REGION_MARK=$MARK_A,$ENV_COMMON script,roles,kube,work,cache" ] \
  && pass "R2 the reaper runs hourly with this region's mark and no OpenBao token" || fail "R2 reaper: $(cj "$TMP/a.yaml" "openbao-db-reap-$BASE")"
rules="$(one "$TMP/a.yaml" 'select(.kind == "Role") | .rules[] | ((.apiGroups | join(",")) + "|" + (.resources | join(",")) + "|" + ((.resourceNames // []) | join(",")) + "|" + (.verbs | join(",")))' | tr '\n' ';')"
[ "$rules" = "|pods||get,list;|pods/exec||get,create;external-secrets.io|pushsecrets||get;|configmaps||create;|configmaps|app-openbao-db-rotation|get,patch;secrets-store.csi.x-k8s.io|secretproviderclasses||get,list;generators.external-secrets.io|fakes|app-db-region-readers|get,patch;" ] \
  && pass "R2 the Role adds only get on pushsecrets, create on configmaps, get and patch on the status ConfigMap and on the readers' report, and get and list on SecretProviderClasses" || fail "R2 Role: $rules"

# R3
want_b="ConfigMap app-db-openbao-db-ca
ConfigMap app-db-openbao-db-roles
ConfigMap openbao-db-rotate-$BASE
CronJob openbao-db-rotate-$BASE
Fake app-db-region-readers
Fake app-db-region-view
PushSecret app-db-region-readers
PushSecret app-db-region-view
Role fx-openbao-db-binder
RoleBinding fx-openbao-db-binder
ServiceAccount fx-openbao-db-binder"
[ "$(ids "$TMP/b.yaml")" = "$(printf '%s\n' "$want_b" | sort)" ] && [ "$(view "$TMP/b.yaml")" = a ] \
  && [ "$(ps "$TMP/b.yaml" app-db-region-view)" = "1m Replace None ClusterSecretStore/vault-region1,ClusterSecretStore/vault-a Fake/app-db-region-view primary>openova/apps/acme/db.regions/app/b#primary" ] \
  && pass "R3 region b, primary a: no binder Job, no copy, no reaper; its view names a; the readers' report; the rotator" \
  || fail "R3 objects of region b: $(ids "$TMP/b.yaml" | tr '\n' ';')"

# R4
same() { one "$1" "select(.kind == \"ConfigMap\" and .metadata.name == \"$2\") | .data | tojson"; }
r4=0
for f in a b a-after b-after; do
  [ "$(same "$TMP/$f.yaml" app-db-openbao-db-roles)" = "$(same "$TMP/a.yaml" app-db-openbao-db-roles)" ] || r4=1
  [ "$(same "$TMP/$f.yaml" "openbao-db-rotate-$BASE")" = "$(same "$TMP/a.yaml" "openbao-db-rotate-$BASE")" ] || r4=1
done
[ "$(ids "$TMP/b-after.yaml" | sed -E 's/openbao-db-bind-[0-9a-f]{10}$/openbao-db-bind-HASH/' | sort)" = "$(printf '%s\n' "$want_a" | sort)" ] || r4=1
[ "$(ids "$TMP/a-after.yaml")" = "$(printf '%s\n' "$want_b" | sort)" ] || r4=1
[ "$(ps "$TMP/b-after.yaml" "$COPY")" = "1m Replace None ClusterSecretStore/vault-region1,ClusterSecretStore/vault-a VaultDynamicSecret/$COPY $(both a)" ] || r4=1
[ "$(ps "$TMP/a-after.yaml" app-db-region-view)" = "1m Replace None ClusterSecretStore/vault-region1,ClusterSecretStore/vault-b Fake/app-db-region-view primary>openova/apps/acme/db.regions/app/a#primary" ] || r4=1
[ "$(view "$TMP/a-after.yaml")" = b ] || r4=1
[ "$(cj "$TMP/b-after.yaml" "openbao-db-rotate-$BASE")" = "$(printf '%s' "$want_rot" | sed 's/SELF_REGION=a,PRIMARY_REGION=a,PEER_REGIONS=b/SELF_REGION=b,PRIMARY_REGION=b,PEER_REGIONS=a/')" ] || r4=1
render --set-json "regions=$(reg a a b)" > "$TMP/a-back.yaml"
cmp -s "$TMP/a.yaml" "$TMP/a-back.yaml" || r4=1
[ "$r4" = 0 ] && pass "R4 the switch a to b and back: only the owner's objects move; work list, rotator script, view keys and copy key stay" || fail "R4 the switch moves more than the owner's objects"

# R5
scr() { one "$1" 'select(.kind == "ConfigMap" and (.metadata.name | test("^openbao-db-bind-"))) | .data["bind.sh"]'; }
B5="$TMP/r5bin"; mkdir -p "$B5"
# kubectl: the running primary app-db-1; psql answers the probe "primary||" and takes the setup step.
cat > "$B5/kubectl" <<'EOF'
#!/bin/sh
case "$*" in
  *"get pods"*) printf 'app-db-1'; exit 0 ;;
  *"get configmap app-db-openbao-db-rotation --ignore-not-found"*) [ -f "$R/memory" ] && cat "$R/memory"; exit 0 ;;
  *"exec -i app-db-1 -c postgres -- psql"*) q="$(cat)"; case "$q" in *pg_is_in_recovery*) echo 'primary||' ;; esac; exit 0 ;;
esac
echo "unexpected kubectl $*" >&2; exit 3
EOF
# curl: OpenBao grants every path; the body of each write to db/ is kept in $R/<path with _ for />.
cat > "$B5/curl" <<'EOF'
#!/bin/sh
m=GET; data=""; url=""; ca=""
while [ $# -gt 0 ]; do
  case "$1" in
    -X) m="$2"; shift 2 ;;
    --data-binary) data="$2"; shift 2 ;;
    --cacert) ca="$2"; shift 2 ;;
    -H|-w|--max-time|--retry) shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
[ -n "$ca" ] && [ "$ca" = "${BAO_CACERT:-}" ] || url="no-cacert"
p="${url#*/v1/}"; b=""
case "$data" in @-|@/dev/stdin) b="$(cat)" ;; @*) b="$(cat "${data#@}")" ;; esac
echo "$m $p" >> "$R/calls"
case "$p" in
  auth/kubernetes/login) printf '{"auth":{"client_token":"t"}}\n200' ;;
  sys/capabilities-self) printf '{"%s":["create","update"]}\n200' "$(printf '%s' "$b" | jq -r '.paths[0]')" ;;
  db/static-roles/*) [ "$m" != GET ] || { [ -f "$R/has" ] && printf '{"data":{"username":"app_user"}}\n200' || printf '{"errors":[]}\n404'; exit 0; }
    printf '%s\n' "$b" > "$R/$(printf '%s' "$p" | tr '/' '_')"; printf '\n204' ;;
  db/*) printf '%s\n' "$b" > "$R/$(printf '%s' "$p" | tr '/' '_')"; printf '\n204' ;;
  *) printf '\n204' ;;
esac
EOF
chmod +x "$B5"/*
# binder <render> <dir>: one run of that render's binder script; its exit code in <dir>/rc.
binder() {
  local R="$2"; mkdir -p "$R/work" "$R/kube" "$R/roles"; : > "$R/calls"; printf 'jwt' > "$R/jwt"; printf 'token' > "$R/kube/token"
  scr "$1" > "$R/bind.sh"
  one "$1" 'select(.kind == "ConfigMap" and .metadata.name == "app-db-openbao-db-roles") | .data | to_entries | .[] | .key' | while read -r k; do
    one "$1" "select(.kind == \"ConfigMap\" and .metadata.name == \"app-db-openbao-db-roles\") | .data[\"$k\"]" > "$R/roles/$k"
  done
  set +e
  env R="$R" PATH="$B5:$PATH" BAO_ADDR=http://bao BAO_CACERT=/etc/openbao-listener/ca.crt BAO_K8S_AUTH_PATH=kubernetes BAO_ROLE=db-binder JWT_FILE="$R/jwt" \
    KUBE_API=https://kube KUBE_DIR="$R/kube" DB_NAMESPACE=acme DB_CLUSTER=app-db STATUS_NAME=app-db-openbao-db-rotation ROLES_DIR="$R/roles" WORK_DIR="$R/work" HOME="$R/work" \
    sh "$R/bind.sh" > "$R/log" 2>&1
  echo $? > "$R/rc"
  set -e
}
tpl() { jq -r 'if has("username_template") then .username_template else "none" end' "$1" 2>/dev/null || echo unreadable; }
binder "$TMP/a.yaml" "$TMP/r5a"; binder "$TMP/b-after.yaml" "$TMP/r5b"; binder "$TMP/single.yaml" "$TMP/r5s"
r5="$(for d in r5a r5b r5s; do printf '%s rc%s %s | %s | %s;' "$d" "$(cat "$TMP/$d/rc")" "$(grep -E '^POST db/' "$TMP/$d/calls" | tr '\n' ',')" \
  "$(tpl "$TMP/$d/db_config_acme.app-db")" "$(tpl "$TMP/$d/db_roles_acme.reports.appdb.ro")"; done)"
want5="r5a rc0 POST db/config/acme.app-db,POST db/roles/acme.reports.appdb.ro, | dbe-$MARK_A-{{random 20 | lowercase}}-{{unix_time}} | none;"
want5="${want5}r5b rc0 POST db/config/acme.app-db,POST db/roles/acme.reports.appdb.ro, | dbe-$MARK_B-{{random 20 | lowercase}}-{{unix_time}} | none;"
want5="${want5}r5s rc0 POST db/config/acme.app-db,POST db/static-roles/acme.app.appdb,POST db/roles/acme.reports.appdb.ro, | none | none;"
[ "$r5" = "$want5" ] \
  && pass "R5 across regions the binder writes no static role and its connection names users dbe-<its region's mark>-... (a, then b after the switch), the dynamic role no template; one region as before" \
  || fail "R5 binder writes: $r5"

mkdir -p "$TMP/r5h" "$TMP/r5m"; : > "$TMP/r5h/has"
echo '{"metadata":{"annotations":{"secrets.openova.io/db-login-memory":"{\"acme.app.appdb\":{\"login\":\"app_user_b\"}}"}}}' > "$TMP/r5m/memory"
binder "$TMP/single.yaml" "$TMP/r5h"; binder "$TMP/single.yaml" "$TMP/r5m"
[ "$(cat "$TMP/r5h/rc")$(cat "$TMP/r5m/rc")" = 00 ] && ! grep -q -E '^(POST|PUT|DELETE) db/static-roles/' "$TMP/r5h/calls" "$TMP/r5m/calls" \
  && [ "$(jq -r .rotation_period "$TMP/r5s/db_static-roles_acme.app.appdb")" = 87600h ] \
  && pass "R5 a second run of the binder writes no static role that exists, nor one whose login the rotator remembers; the first one carries the timer of ten years" \
  || fail "R5 second run: rc $(cat "$TMP/r5h/rc") $(cat "$TMP/r5m/rc") $(grep static-roles "$TMP/r5h/calls" "$TMP/r5m/calls" | tr '\n' ';')"

# R6
refused() {  # $1 name, $2 the message, $3.. helm args
  local n="$1" m="$2"; shift 2
  if render "$@" > "$TMP/r6.yaml" 2> "$TMP/r6.err"; then fail "R6 $n: rendered"
  elif grep -q -F -- "$m" "$TMP/r6.err"; then pass "R6 $n: refused"
  else fail "R6 $n: $(tail -n 1 "$TMP/r6.err")"; fi
}
refused "a name that is not [a-z0-9-]" 'regions.name "App" is not [a-z0-9-]' --set-json 'regions={"name":"App","self":"a","primary":"a","peers":["b"]}'
refused "a name of 41 characters" 'is not [a-z0-9-] of at most 40 characters' --set-json 'regions={"name":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","self":"a","primary":"a","peers":["b"]}'
refused "a region id that is not a DNS label" 'region id "B_1" of regions is not a DNS label' --set-json 'regions={"name":"app","self":"a","primary":"a","peers":["B_1"]}'
refused "a primary that is neither self nor a peer" 'regions.primary "c" is neither self ("a") nor a peer' --set-json 'regions={"name":"app","self":"a","primary":"c","peers":["b"]}'
refused "self listed as a peer" 'share the mark' --set-json 'regions={"name":"app","self":"a","primary":"a","peers":["a"]}'
refused "a static role whose second login would not fit" 'its second login' --set-json "static=[{\"serviceAccount\":\"app\",\"database\":\"appdb\",\"role\":\"$(printf 'r%.0s' $(seq 62))\"}]"
refused "another entry named like a second login" '"app_user_b" is the second login of static role "app_user"' --set-json 'static=[{"serviceAccount":"app","database":"appdb","role":"app_user"},{"serviceAccount":"web","database":"appdb","role":"app_user_b"}]'
refused "a word for a change that is not a word" 'is not a word of at most 64' --set 'openova.secrets.dbPasswordChange=a b'
refused "peers that are not a list" 'regions.peers must be a list' --set-json 'regions={"name":"app","self":"a","primary":"a","peers":"b"}'

# R7
cons() { one "$1" 'select(.kind == "SecretProviderClass") | .spec.parameters.objects' | grep -E 'secretPath' | sort -u | sed 's/^ *secretPath: //'; }
for r in "a a b" "b a a" "a b b" "b b a"; do
  set -- $r
  render --set-json "regions=$(reg "$1" "$2" "$3")" --set-json 'consumer={"serviceAccount":"app","database":"appdb","mode":"static"}' > "$TMP/c-$1-$2.yaml"
done
render --set-json 'consumer={"serviceAccount":"app","database":"appdb","mode":"static"}' > "$TMP/c-single.yaml"
r7=0
for f in c-a-a c-b-a c-a-b c-b-b; do [ "$(cons "$TMP/$f.yaml")" = "secret/data/$K" ] || r7=1; done
[ "$(cons "$TMP/c-single.yaml")" = "db/static-creds/acme.app.appdb" ] || r7=1
objs="$(one "$TMP/c-b-a.yaml" 'select(.kind == "SecretProviderClass") | .spec.parameters.objects' | grep -c -E '^- objectName: (username|password)$' || true)"
[ "$objs" = 2 ] || r7=1
[ "$r7" = 0 ] && pass "R7 the test consumer reads secret/data/$K, files username and password, in both regions and across the switch both ways; one region reads db/static-creds" \
  || fail "R7 consumer paths: $(cons "$TMP/c-b-a.yaml") / $(cons "$TMP/c-single.yaml")"
if render --set-json "regions=$(reg b a a)" --set-json 'consumer={"serviceAccount":"reports","database":"appdb","mode":"ro"}' > "$TMP/r7.yaml" 2> "$TMP/r7.err"; then fail "R7 a dynamic user in region b rendered"
elif grep -q -F 'reports asks for a dynamic user (ro) of database appdb in region b, but the database is primary in region a: a standby cannot issue a user and its store cannot renew one, so a consumer outside the primary region reads the static role'"'"'s copy (mode static)' "$TMP/r7.err"; then pass "R7 a dynamic user outside the primary region is refused with its sentence"
else fail "R7 dynamic refusal: $(tail -n 1 "$TMP/r7.err")"; fi
render --set-json "regions=$(reg a a b)" --set-json 'consumer={"serviceAccount":"reports","database":"appdb","mode":"ro"}' > "$TMP/r7a.yaml"
[ "$(cons "$TMP/r7a.yaml")" = "db/creds/acme.reports.appdb.ro" ] && pass "R7 a dynamic user is read in the primary region at db/creds" || fail "R7 dynamic in a: $(cons "$TMP/r7a.yaml")"
refused "a consumer mode that is none of static, ro and rw" 'mode "admin" of app/appdb is none of static, ro and rw' --set-json 'consumer={"serviceAccount":"app","database":"appdb","mode":"admin"}'

# ---------------------------------------------------------------- the rotator
one "$TMP/a.yaml" "select(.kind == \"ConfigMap\" and .metadata.name == \"openbao-db-rotate-$BASE\") | .data[\"rotate.sh\"]" > "$TMP/rotate.sh"
BIN="$TMP/bin"
mkdir -p "$BIN"
# date: the fake clock.
printf '%s\n' '#!/bin/sh' 'cat "$S/now"' > "$BIN/date"
# curl: this region's OpenBao. State in $S: view-<region>, readers-<region>, copy ("<login> <written at>"),
# role-<name> ("<login> <last change> <period seconds>"), fail-<call>; every call is logged in $S/calls.
cat > "$BIN/curl" <<'EOF'
#!/bin/sh
m=GET; data=""; url=""; ca=""
while [ $# -gt 0 ]; do
  case "$1" in
    -X) m="$2"; shift 2 ;;
    --data-binary) data="$2"; shift 2 ;;
    --cacert) ca="$2"; shift 2 ;;
    -H|-w|--max-time|--retry) shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
[ -n "$ca" ] && [ "$ca" = "${BAO_CACERT:-}" ] || url="no-cacert"
p="${url#*/v1/}"
b=""; case "$data" in @-) b="$(cat)" ;; @*) b="$(cat "${data#@}")" ;; esac
iso() { jq -n -r --argjson e "$1" '$e | todate | sub("Z$"; ".123456789Z")'; }
out() { printf '%s\n%s' "$2" "$1"; exit 0; }
case "$m $p" in
  "POST auth/kubernetes/login") [ -f "$S/login-refused" ] && out 403 '{"errors":["permission denied"]}'; out 200 '{"auth":{"client_token":"s.stand-in"}}' ;;
  "POST auth/token/revoke-self") out 204 '' ;;
  "POST sys/capabilities-self") out 200 "$(printf '%s' "$b" | jq -c '{(.paths[0]): ["create", "update", "delete"]}')" ;;
esac
echo "$m $p" >> "$S/calls"
[ -f "$S/fail-$m" ] && out 500 '{"errors":["stand-in failure"]}'
n="${p##*/}"
case "$m $p" in
  "GET secret/data/openova/apps/acme/db.regions/app/"*/readers)
    r="${p%/readers}"; r="${r##*/}"; [ -f "$S/readers-$r" ] || out 404 '{"errors":[]}'
    out 200 "$(jq -n -c --rawfile r "$S/readers-$r" '{data: {data: {readers: ($r | rtrimstr("\n"))}}}')" ;;
  "GET secret/data/openova/apps/acme/db.static/acme/app/appdb")
    [ -f "$S/copy" ] || out 404 '{"errors":[]}'
    set -- $(cat "$S/copy"); out 200 "{\"data\":{\"data\":{\"username\":\"$1\",\"password\":\"stand-in\"},\"metadata\":{\"created_time\":\"$(iso "$2")\"}}}" ;;
  "GET secret/data/openova/apps/acme/db.regions/app/"*)
    [ -f "$S/view-$n" ] || out 404 '{"errors":[]}'
    at="$(cat "$S/view-$n.at" 2>/dev/null || echo $(($(cat "$S/now") - 86400)))"
    out 200 "{\"data\":{\"data\":{\"primary\":\"$(cat "$S/view-$n")\"},\"metadata\":{\"created_time\":\"$(iso "$at")\",\"version\":1}}}" ;;
  "GET db/static-roles/"*)
    [ -f "$S/role-$n" ] || out 404 '{"errors":[]}'
    set -- $(cat "$S/role-$n"); out 200 "{\"data\":{\"username\":\"$1\",\"last_vault_rotation\":\"$(iso "$2")\",\"rotation_period\":$3}}" ;;
  "DELETE db/static-roles/"*) rm -f "$S/role-$n"; out 204 '' ;;
  "POST db/static-roles/"*)
    per="$(printf '%s' "$b" | jq -r '.rotation_period')"; u="$(printf '%s' "$b" | jq -r '.username')"; [ "$per" = 87600h ] || out 400 '{"errors":["unexpected period"]}'
    if [ -f "$S/role-$n" ]; then set -- $(cat "$S/role-$n"); [ "$1" = "$u" ] || out 500 '{"errors":["cannot update static database role '"'"'username'"'"'"]}'; echo "$1 $2 315360000" > "$S/role-$n"; echo "update $n" >> "$S/events"; out 204 ''; fi
    echo "$u $(cat "$S/now") 315360000" > "$S/role-$n"; echo "password $n $u" >> "$S/events"
    [ "$(cut -d' ' -f1 "$S/copy" 2>/dev/null)" != "$u" ] || echo "$n $u" >> "$S/locked-out"
    out 204 '' ;;
esac
out 404 '{"errors":["no such path"]}'
EOF
# kubectl: the PushSecret's status ($S/ps.json), the status ConfigMap ($S/status.json, written only on the
# resourceVersion it has), the readers' report ($S/readers), no SecretProviderClass of a fixed user name, and
# the primary instance: of the three logins only app_user has a password and no session is open.
cat > "$BIN/kubectl" <<'EOF'
#!/bin/sh
case "$*" in
  *"get pushsecret"*) [ -f "$S/ps.json" ] && cat "$S/ps.json" && exit 0; echo 'Error from server (NotFound)' >&2; exit 1 ;;
  *"get configmap app-openbao-db-rotation"*) [ -f "$S/status.json" ] && cat "$S/status.json"; exit 0 ;;
  *"create configmap app-openbao-db-rotation"*) echo '{"metadata":{"resourceVersion":"1"}}' > "$S/status.json"; exit 0 ;;
  *"apply --server-side"*)
    f=""; while [ $# -gt 0 ]; do [ "$1" = -f ] && f="$2"; shift; done
    [ -f "$S/fail-apply" ] && exit 1
    v="$(jq -r .metadata.resourceVersion "$S/status.json")"
    [ "$(jq -r .metadata.resourceVersion "$f")" = "$v" ] || { echo 'the object has been modified' >&2; exit 1; }
    jq --arg v $((v + 1)) '.metadata.resourceVersion = $v' "$f" > "$S/status.next"; mv "$S/status.next" "$S/status.json"; printf '%s' $((v + 1)); exit 0 ;;
  *"get secretproviderclasses"*) echo '{"items":[]}'; exit 0 ;;
  *"patch fakes.generators.external-secrets.io app-db-region-readers"*)
    f=""; while [ $# -gt 0 ]; do [ "$1" = --patch-file ] && f="$2"; shift; done; jq -r .spec.data.readers "$f" > "$S/readers"; exit 0 ;;
  *"get pods"*) printf 'app-db-1'; exit 0 ;;
  *"exec -i app-db-1 -c postgres -- psql"*)
    q="$(cat)"
    case "$q" in
      *pg_is_in_recovery*) echo primary ;;
      *pg_stat_activity*) printf 'app_user|set|0|\napp_user_b|none|0|\napp_user_c|absent|0|\n' ;;
    esac; exit 0 ;;
  *"exec -i app-db-1 -c postgres -- sh -c"*) cat > /dev/null; echo 1; exit 0 ;;
esac
echo "unexpected kubectl $*" >&2; exit 3
EOF
chmod +x "$BIN"/*
mkdir -p "$TMP/roles" "$TMP/kube"
one "$TMP/a.yaml" 'select(.kind == "ConfigMap" and .metadata.name == "app-db-openbao-db-roles") | .data | to_entries | .[] | .key' | while read -r k; do
  one "$TMP/a.yaml" "select(.kind == \"ConfigMap\" and .metadata.name == \"app-db-openbao-db-roles\") | .data[\"$k\"]" > "$TMP/roles/$k"
done
: > "$TMP/jwt"; : > "$TMP/kube/token"
# rot <state dir> <self> <primary> <peer>: one run of the rotator; its exit code in $S/rc.
rot() {
  local S="$1"; rm -rf "$S/w"; mkdir -p "$S/w"; : > "$S/calls"
  set +e
  env S="$S" PATH="$BIN:$PATH" BAO_ADDR=http://bao BAO_CACERT=/etc/openbao-listener/ca.crt BAO_K8S_AUTH_PATH=kubernetes BAO_ROLE=db-binder JWT_FILE="$TMP/jwt" \
    PAIR_NAME=app SELF_REGION="$2" PRIMARY_REGION="$3" PEER_REGIONS="$4" WAIT_REGIONS= CHANGE_WORD= RETRY_PAUSE=0 ROTATE_EVERY=2592000 STATUS_NAME=app-openbao-db-rotation \
    KUBE_API=https://kube KUBE_DIR="$TMP/kube" DB_NAMESPACE=acme DB_CLUSTER=app-db ROLES_DIR="$TMP/roles" WORK_DIR="$S/w" \
    sh "$TMP/rotate.sh" > "$S/log" 2>&1
  echo $? > "$S/rc"
  set -e
}
state() { jq -r '.data["acme.app.appdb"] // "none" | split(" ")[0]' "$1/status.json" 2>/dev/null || echo none; }
pstat() {  # $1 dir $2 ready $3 refresh time (epoch) $4 message
  jq -n --arg r "$2" --arg t "$(jq -n -r --argjson e "$3" '$e | todate')" --arg m "$4" \
    '{status: {refreshTime: $t, conditions: [{type: "Ready", status: $r, message: $m}]}}' > "$1/ps.json"
}
T0=1800000000
DAY=86400
# steady <dir> <peer>...: the memory of a region that has watched its logins and readers for 40 days, and the
# peers' reports of theirs.
steady() {
  local S="$1" q; shift
  jq -n --arg t $((T0 - 40 * DAY)) '{"acme.app.appdb": {readers: $t, seen_app_user: $t, seen_app_user_b: $t, seen_app_user_c: $t}} | {metadata: {resourceVersion: "1", annotations: {"secrets.openova.io/db-login-memory": tojson}}}' > "$S/status.json"
  for q in "$@"; do echo "acme.app.appdb=$((T0 - 40 * DAY))=app_user" > "$S/readers-$q"; done
}

# S1: every combination.
cells=0; bad=""
for own in self other; do for peer in self other none; do for vage in settled fresh; do for have in yes no; do for copy in current behind failed; do for due in yes no; do
  S="$TMP/s1/$own-$peer-$vage-$have-$copy-$due"; mkdir -p "$S"; : > "$S/events"; steady "$S" b
  echo "$T0" > "$S/now"
  [ "$vage" = fresh ] && echo $((T0 - 300)) > "$S/view-b.at"
  L=$((T0 - DAY)); [ "$due" = yes ] && L=$((T0 - 31 * DAY))
  echo "app_user $((L + 60))" > "$S/copy"
  [ "$have" = yes ] && echo "app_user $L 315360000" > "$S/role-acme.app.appdb"
  case "$peer" in self) echo a > "$S/view-b" ;; other) echo b > "$S/view-b" ;; esac
  case "$copy" in current) pstat "$S" True $((L + 60)) "" ;; behind) pstat "$S" True $((L - 60)) "" ;; failed) pstat "$S" False $((L + 60)) "could not write secret openova/apps/acme/db.static/acme/app/appdb to store vault-b: connection refused" ;; esac
  prim=a; [ "$own" = other ] && prim=b
  rot "$S" a "$prim" b
  # The decided state and the calls it may make.
  if [ "$own" = other ]; then want=not-owner; wev=""
  elif [ "$peer" != self ]; then want=regions-disagree; wev=""
  elif [ "$have" = no ] && [ "$vage" = fresh ]; then want=settling; wev=""
  elif [ "$have" = no ]; then want=taken-over; wev="password acme.app.appdb app_user_b"
  elif [ "$copy" != current ]; then want=copy-pending; wev=""
  elif [ "$due" = yes ]; then want=rotated; wev="password acme.app.appdb app_user_b"
  else want=current; wev=""; fi
  gev="$(cat "$S/events")"
  held=no; [ -f "$S/role-acme.app.appdb" ] && held=yes
  wheld=$have; case "$want" in not-owner) wheld=no ;; taken-over) wheld=yes ;; esac
  cells=$((cells + 1))
  if [ "$(state "$S")" != "$want" ] || [ "$gev" != "$wev" ] || [ "$held" != "$wheld" ] || [ -f "$S/locked-out" ] || [ "$(cat "$S/rc")" != 0 ]; then
    bad="$bad $own-$peer-$vage-$have-$copy-$due:$(state "$S")/$(echo "$gev" | tr '\n' ',')/$held/rc$(cat "$S/rc")"
  fi
done; done; done; done; done; done
[ "$cells" = 144 ] && [ -z "$bad" ] && pass "S1 144 cells of views, the age of the peer's view, role, copies and age: each gives its state and only its calls, and none sets the login the copy names" || fail "S1 cells $cells, wrong:$bad"
S="$TMP/s1/self-self-settled-yes-failed-yes"
grep -q -F "copy-pending $T0 the stores of a and b do not show the password set at $((T0 - 31 * DAY)) (login app_user) yet (PushSecret $COPY, Ready False: could not write secret openova/apps/acme/db.static/acme/app/appdb to store vault-b: connection refused); the pods hold login app_user, which stays valid, and no change starts before they do" "$S/status.json" \
  && pass "S1 a failed write of a copy is reported in the status with External Secrets' message" || fail "S1 status of a failed write: $(cat "$S/status.json")"
S="$TMP/s1/self-other-settled-yes-current-no"
grep -q -F "regions-disagree $T0 region a names itself primary and region b names b, so neither region rotates; the static role stays in this store and its password is unchanged" "$S/status.json" \
  && pass "S1 when the regions disagree the status says so and the static role stays with its password" || fail "S1 disagree status: $(cat "$S/status.json")"
S="$TMP/s1/self-self-fresh-no-current-no"
grep -q -F "settling $T0 every region names a primary since $((T0 - 300)); this region takes the role over at $((T0 + 600)) at the earliest, once the former owner's copy writer and static role are gone" "$S/status.json" \
  && pass "S1 a take-over waits until the view naming this region is 900 s old, and the status says when" || fail "S1 settling status: $(cat "$S/status.json")"
S="$TMP/s1-two-peers"; mkdir -p "$S"; : > "$S/events"; steady "$S" b c; echo "app_user $((T0 - DAY))" > "$S/copy"; echo "$T0" > "$S/now"
echo a > "$S/view-b"; echo a > "$S/view-c"; echo $((T0 - 300)) > "$S/view-c.at"
rot "$S" a a "b c"
[ "$(state "$S")" = settling ] && [ ! -s "$S/events" ] && [ ! -f "$S/role-acme.app.appdb" ] \
  && pass "S1 with two peers the newest view decides: a view of 300 s keeps the take-over back although the other is a day old" \
  || fail "S1 two peers: $(state "$S") $(cat "$S/events")"

# S2
S="$TMP/s2"; mkdir -p "$S"; : > "$S/events"; steady "$S" b; echo "app_user $((T0 - DAY + 60))" > "$S/copy"; echo "$T0" > "$S/now"; echo a > "$S/view-b"
echo "app_user $((T0 - DAY)) 2592000" > "$S/role-acme.app.appdb"; pstat "$S" True $((T0 - 100)) ""
rot "$S" a a b
[ "$(cat "$S/events")" = "update acme.app.appdb" ] && [ "$(cat "$S/role-acme.app.appdb")" = "app_user $((T0 - DAY)) 315360000" ] && [ "$(state "$S")" = current ] \
  && pass "S2 a static role with OpenBao's 720h timer gets the timer of ten years, and its password stays" || fail "S2 $(cat "$S/events") $(cat "$S/role-acme.app.appdb")"

# S3: the fake clock.
S="$TMP/s3"; mkdir -p "$S"; : > "$S/events"; echo a > "$S/view-b"; steady "$S" b
echo "app_user $((T0 - 31 * DAY)) 315360000" > "$S/role-acme.app.appdb"; echo "app_user $((T0 - 31 * DAY + 60))" > "$S/copy"; pstat "$S" True $((T0 - 31 * DAY + 60)) ""
s3=""
echo "$T0" > "$S/now"; rot "$S" a a b; s3="$s3 $(state "$S")"                         # due: the other login at T0
pstat "$S" True $((T0 - 30)) ""                                                         # the last refresh was before it
echo $((T0 + 31 * DAY)) > "$S/now"; rot "$S" a a b; s3="$s3 $(state "$S")"           # 31 days later, the copies behind
pstat "$S" False $((T0 - 30)) "could not write secret to store vault-b"                 # the next write failed
echo $((T0 + 62 * DAY)) > "$S/now"; rot "$S" a a b; s3="$s3 $(state "$S")"
echo "app_user_b $T0" > "$S/copy"; pstat "$S" True "$T0" ""                            # a refresh in the same second
rot "$S" a a b; s3="$s3 $(state "$S")"
pstat "$S" True $((T0 + 60)) ""                                                         # the next refresh holds it
echo "acme.app.appdb=$((T0 - 40 * DAY))=app_user_b" > "$S/readers-b"
rot "$S" a a b; s3="$s3 $(state "$S")"
[ "$s3" = " rotated copy-pending copy-pending copy-pending rotated" ] && [ "$(tr '\n' ';' < "$S/events")" = "password acme.app.appdb app_user_b;password acme.app.appdb app_user;" ] && [ ! -f "$S/locked-out" ] \
  && pass "S3 no second change while the copies are behind or a write failed, even 31 and 62 days on; one, back to the first login, once they hold it" || fail "S3 states:$s3 events $(tr '\n' ',' < "$S/events") $(tail -n 2 "$S/log")"
refresh="$(one "$TMP/a.yaml" "select(.kind == \"PushSecret\" and .metadata.name == \"$COPY\") | .spec.refreshInterval")"
poll="$(awk '$1 == "rotationPollInterval:" {print $2}' "$CSI_VALUES")"
case "$refresh" in *m) R=$(( ${refresh%m} * 60 )) ;; *s) R=${refresh%s} ;; *) R=x ;; esac
P="${poll%s}"
# The worst case over every phase of the refresh and of the poll, on the fake clock, in steps of 10 s.
worst=0
if [ "$R" != x ] && [ -n "$P" ]; then
  # A rotation at T0 + er, er in [0, R): External Secrets refreshes at T0 + kR, and the first
  # refresh strictly later than the rotation (a refresh in the same second does not count) is
  # T0 + R; the pod's file changes at its first poll at or after that, its polls at T0 + pp + kP.
  for er in $(seq 0 10 $((R - 1))); do for pp in $(seq 0 10 $((P - 1))); do
    t=$((T0 + er)); store=$((T0 + R))
    pod=$(( T0 + pp )); while [ "$pod" -lt "$store" ]; do pod=$((pod + P)); done
    [ $((pod - t)) -gt "$worst" ] && worst=$((pod - t))
  done; done
fi
grep -q -F '3660 s at worst while both writes succeed' "$LIB/templates/_db-regions.tpl" && [ "$R" = 60 ] && [ "$P" = 3600 ] && [ "$worst" -le 3660 ] && [ "$worst" -ge 3600 ] \
  && pass "S3 the bound: refresh ${R}s and CSI poll ${P}s give at most 3660 s from a change to a pod's file (measured $worst s on the fake clock), as the template states" \
  || fail "S3 bound: refresh $refresh poll $poll worst $worst"

# S4: two regions, a switch both ways and a failover.
A="$TMP/s4a"; B="$TMP/s4b"; mkdir -p "$A" "$B"; : > "$A/events"; : > "$B/events"
echo "$T0" > "$A/now"; echo "$T0" > "$B/now"
VA=a; VB=a; ALIVE_A=yes
# A steady start: a holds the role, every view names a since a day.
echo "app_user $((T0 - DAY)) 315360000" > "$A/role-acme.app.appdb"; steady "$A" b; steady "$B" a; echo "app_user $((T0 - DAY + 60))" > "$A/copy"; cp "$A/copy" "$B/copy"; pstat "$A" True $((T0 - DAY + 60)) ""
for X in "$A" "$B"; do echo a > "$X/view-a"; echo a > "$X/view-b"; echo $((T0 - DAY)) > "$X/view-a.at"; echo $((T0 - DAY)) > "$X/view-b.at"; done
s4=""; viol=""
# put <store> <region> <value>: External Secrets writes a view, a new version only on a change.
put() { [ "$(cat "$1/view-$2" 2>/dev/null)" = "$3" ] || { echo "$3" > "$1/view-$2"; cat "$1/now" > "$1/view-$2.at"; }; }
step() {  # $1 label, $2 (optional) seconds until the next step, 600 else: the views are pushed (both stores reachable unless A is gone), then each live rotator runs once
  put "$A" a "$VA"; put "$B" b "$VB"
  [ "$ALIVE_A" = yes ] && { put "$B" a "$VA"; put "$A" b "$VB"; }
  : > "$A/events.step"; : > "$B/events.step"
  local na nb
  na=$(wc -l < "$A/events"); nb=$(wc -l < "$B/events")
  [ "$ALIVE_A" = yes ] && rot "$A" a "$VA" b
  rot "$B" b "$VB" a
  local ra rb
  ra=$(tail -n +$((na + 1)) "$A/events" | grep -c password || true); rb=$(tail -n +$((nb + 1)) "$B/events" | grep -c password || true)
  [ $((ra + rb)) -le 1 ] || viol="$viol $1:both-change"
  [ "$ra" = 0 ] || { [ "$VA" = a ] && [ "$(cat "$A/view-b" 2>/dev/null)" = a ]; } || viol="$viol $1:a-rotated-without-both-views"
  [ "$rb" = 0 ] || { [ "$VB" = b ] && [ "$(cat "$B/view-a" 2>/dev/null)" = b ]; } || viol="$viol $1:b-rotated-without-both-views"
  local ha=0 hb=0
  [ -f "$A/role-acme.app.appdb" ] && [ "$ALIVE_A" = yes ] && ha=1; [ -f "$B/role-acme.app.appdb" ] && hb=1
  [ $((ha + hb)) -le 1 ] || viol="$viol $1:both-hold"
  s4="$s4 $1=$ha$hb"
  # External Secrets of the owner copies the new login (refresh strictly after the change) and each region's report.
  for X in "$A" "$B"; do
    pstat "$X" True $(( $(cat "$X/now") + 60 )) ""
    [ -f "$X/role-acme.app.appdb" ] || continue
    [ "$X" = "$B" ] || [ "$ALIVE_A" = yes ] || continue
    u="$(cut -d' ' -f1 "$X/role-acme.app.appdb") $(( $(cut -d' ' -f2 "$X/role-acme.app.appdb") + 60 ))"
    for Y in "$A" "$B"; do [ "$Y" = "$B" ] || [ "$ALIVE_A" = yes ] || continue; echo "$u" > "$Y/copy"; done
  done
  if [ "$ALIVE_A" = yes ]; then cp "$A/readers" "$B/readers-a"; cp "$B/readers" "$A/readers-b"; fi
  for X in "$A" "$B"; do echo $(( $(cat "$X/now") + ${2:-600} )) > "$X/now"; done
}
step start                            # a owns; the steps are 600 s apart
VA=b; step a-demotes                  # region a's file moves first
VB=b; step b-promotes                 # then region b's: b settles
step b-takes-over                     # 1200 s after a's view named b
step b-steady 10800                   # every pod has the login of b's take-over
VB=a; step b-demotes                  # and back
VA=a; step a-promotes
step a-takes-over 10800              # a begins to watch its logins again: the free one is free in 2 hours
step a-changes
ALIVE_A=no; VB=b; step a-gone         # failover: a is gone, b names itself; a's last view says a
step b-alone
ALIVE_A=yes; VA=b; step a-returns     # a comes back following b and drops its stale role
step b-settles
step b-takes-over-again 10800
step b-changes
VA=a; step a-promotes-first           # a switch whose new owner's file moves first: b holds on
VB=a; step b-follows                  # and lets go once its own file names a
step a-settles
step a-takes-over-last 10800
step a-changes-last
[ -f "$A/locked-out" ] || [ -f "$B/locked-out" ] && viol="$viol a-login-in-use-got-a-password"
[ -z "$viol" ] && [ "$s4" = " start=10 a-demotes=00 b-promotes=00 b-takes-over=01 b-steady=01 b-demotes=00 a-promotes=00 a-takes-over=00 a-changes=10 a-gone=00 b-alone=00 a-returns=00 b-settles=00 b-takes-over-again=00 b-changes=01 a-promotes-first=01 b-follows=00 a-settles=00 a-takes-over-last=00 a-changes-last=10" ] \
  && pass "S4 a switch both ways and a failover: never two stores change the role, a store changes it only when both views name it, never the login the copy names, one holder at most" \
  || fail "S4 holders$s4 violations:$viol"

# S7: one region becomes a pair, the upgrade is rolled back and comes again.
S="$TMP/s7"; mkdir -p "$S"; : > "$S/events"; steady "$S" b; echo "$T0" > "$S/now"
L=$((T0 - DAY)); s7=""
tick() { rot "$S" a a b; s7="$s7 $(state "$S")"; echo $(( $(cat "$S/now") + 600 )) > "$S/now"; }
echo "app_user $L 2592000" > "$S/role-acme.app.appdb"            # as the binder of one region leaves it
tick; tick                                                       # the peer has written no view yet
[ -f "$S/role-acme.app.appdb" ] && echo "app_user $L 2592000" > "$S/role-acme.app.appdb"  # the rollback's binder: an update
tick                                                             # switched on again
echo a > "$S/view-b"; cat "$S/now" > "$S/view-b.at"; pstat "$S" True $((T0 + 60)) ""
echo "app_user $((T0 + 60))" > "$S/copy"                         # External Secrets makes the first copy
tick; tick; tick                                                 # the peer's first view, and past the 900 s
! grep -q password "$S/events" && [ "$(cat "$S/role-acme.app.appdb" 2>/dev/null)" = "app_user $L 315360000" ] \
  && [ "$s7" = " regions-disagree regions-disagree regions-disagree current current current" ] \
  && pass "S7 switching a second region on, a rollback and a second switch-on leave the role and its password" \
  || fail "S7 states:$s7 role: $(cat "$S/role-acme.app.appdb" 2>/dev/null || echo gone) events: $(tr '\n' ',' < "$S/events")"

# S5
S="$TMP/s5"; mkdir -p "$S"; : > "$S/events"; echo "$T0" > "$S/now"; echo b > "$S/view-b"
echo "app_user $T0 315360000" > "$S/role-acme.app.appdb"; touch "$S/fail-DELETE"
rot "$S" a b b
[ "$(cat "$S/rc")" = 1 ] && grep -q -F 'error 1800000000 the topology of region a names b as primary, but removing db/static-roles/acme.app.appdb failed (HTTP 500)' "$S/status.json" \
  && pass "S5 a failed call of OpenBao: the status names it and the run exits 1" || fail "S5 rc $(cat "$S/rc") $(cat "$S/status.json" 2>/dev/null)"

# S8: one run at a time.
S="$TMP/s8"; mkdir -p "$S"; : > "$S/events"; echo "$T0" > "$S/now"; echo a > "$S/view-b"; steady "$S" b
jq '.metadata.annotations["secrets.openova.io/db-login-memory"] |= (fromjson | .run = '$((T0 + 100))' | tojson)' "$S/status.json" > "$S/s" && mv "$S/s" "$S/status.json"
rot "$S" a a b; c1="$(wc -l < "$S/calls") $(cat "$S/rc")"
steady "$S" b; touch "$S/fail-apply"; rot "$S" a a b; c2="$(wc -l < "$S/calls") $(cat "$S/rc")"
rm -f "$S/fail-apply"; steady "$S" b; rot "$S" a a b; c3="$(wc -l < "$S/calls")"
[ "$c1/$c2" = "0 0/0 0" ] && [ "$c3" -gt 0 ] && pass "S8 a run that finds another's lock, or loses the race for it, leaves OpenBao alone; with the lock free it works" || fail "S8 calls and exit codes: $c1, $c2, $c3"

# ---------------------------------------------------------------- the reaper
one "$TMP/a.yaml" "select(.kind == \"ConfigMap\" and .metadata.name == \"openbao-db-reap-$BASE\") | .data[\"reap.sh\"]" > "$TMP/reap.sh"
RB="$TMP/rbin"; mkdir -p "$RB"; cp "$BIN/date" "$RB/date"
cat > "$RB/kubectl" <<'EOF'
#!/bin/sh
case "$*" in
  *"get pods"*) [ -f "$S/nopod" ] || echo "app-db-1"; exit 0 ;;
  *"exec -i app-db-1 -c postgres -- psql"*)
    q="$(cat)"
    case "$q" in
      *pg_is_in_recovery*) cat "$S/role"; exit 0 ;;
      *"LIKE 'dbe-%'"*) cat "$S/rows"; exit 0 ;;
      *"DROP ROLE"*) printf '%s\n' "$q" >> "$S/drops"; printf '%s\n' "$q" | sed -n 's/^    DROP ROLE "\(.*\)";$/\1/p' >> "$S/dropped"; exit 0 ;;
    esac ;;
esac
echo "unexpected kubectl $*" >&2; exit 3
EOF
chmod +x "$RB/kubectl"
reap() {
  local S="$1"; mkdir -p "$S/w"; : > "$S/dropped"
  set +e
  env S="$S" PATH="$RB:$PATH" REGION_MARK="$MARK_A" KUBE_API=https://kube KUBE_DIR="$TMP/kube" DB_NAMESPACE=acme DB_CLUSTER=app-db WORK_DIR="$S/w" \
    sh "$TMP/reap.sh" > "$S/log" 2>&1
  echo $? > "$S/rc"
  set -e
}
S="$TMP/s6"; mkdir -p "$S"; echo "$T0" > "$S/now"; echo primary > "$S/role"; : > "$S/rows"; want=""
i=0
for form in ok bad; do for mark in own other; do for until in none future past; do for deps in 0 1; do
  i=$((i + 1)); r=$(printf 'k%019d' "$i")
  m="$MARK_A"; [ "$mark" = other ] && m="$MARK_B"
  name="dbe-$m-$r-1799990000"; [ "$form" = bad ] && name="dbe-$m-$(printf '%s' "$r" | tr k K)-1799990000"
  u=-; [ "$until" = future ] && u=$((T0 + 3600)); [ "$until" = past ] && u=$((T0 - 3600))
  echo "$name|$u|$deps" >> "$S/rows"
  [ "$form/$mark/$until/$deps" = ok/other/past/0 ] && want="$want$name;"
done; done; done; done
printf '%s\n' "app_user|-|3" "v-kubernet-reports-abcdefghijklmnopqrst-1799990000|$((T0 - 3600))|0" "dbe-zzzzzz-k0000000000000000099-1799990000|$((T0 - 3600))|0" >> "$S/rows"
reap "$S"
[ "$i" = 24 ] && [ "$(cat "$S/rc")" = 0 ] && [ "$(tr '\n' ';' < "$S/dropped")" = "$want" ] \
  && [ "$(grep -c -E '^openbao-db-reap: kept ' "$S/log")" = 26 ] \
  && pass "S6 24 cells and three other names: only a user of another region's mark, past its validity and owning nothing, is dropped; each kept user is named" \
  || fail "S6 rc $(cat "$S/rc") dropped $(tr '\n' ';' < "$S/dropped") want $want kept $(grep -c -E '^openbao-db-reap: kept ' "$S/log")"
if grep -q -F 'r.rolvaliduntil < pg_catalog.now()' "$S/drops" && grep -q -F 'pg_catalog.pg_shdepend' "$S/drops" && grep -q -F 'pg_catalog.pg_terminate_backend' "$S/drops" \
  && [ "$(grep -c -i -E 'cascade|reassign|drop owned' "$S/drops" || true)" = 0 ]; then
  pass "S6 the drop ends the sessions, checks validity and dependencies again and never cascades"
else fail "S6 drop statement: $(head -c 400 "$S/drops")"; fi
S2="$TMP/s6b"; mkdir -p "$S2"; cp "$S/now" "$S/rows" "$S2/"; echo standby > "$S2/role"; reap "$S2"
S3="$TMP/s6c"; mkdir -p "$S3"; cp "$S/now" "$S/rows" "$S3/"; touch "$S3/nopod"; reap "$S3"
[ ! -s "$S2/dropped" ] && [ "$(cat "$S2/rc")" = 0 ] && [ ! -s "$S3/dropped" ] && [ "$(cat "$S3/rc")" = 0 ] \
  && pass "S6 a standby and a missing primary drop nothing" || fail "S6 standby or no pod dropped $(cat "$S2/dropped" "$S3/dropped")"

if [ "$FAIL" = 0 ]; then echo "PASS: the database engine across regions"; else echo "FAIL: the database engine across regions"; exit 1; fi
