#!/usr/bin/env bash
# secrets-lib — the database binder, openova.dbBinder (SEC-290, variant C of
# spike SEC-280).
#
# A fixture chart uses the library through a file dependency and renders
# release fx in namespace acme, Cluster wordpress-db, one static entry
# (service account wordpress, database wordpress, role wordpress_app, setRole
# wordpress) and one dynamic entry (service account reports, mode ro, ttl 2m):
#
#   B1  ConfigMap wordpress-db-openbao-db-roles holds exactly the two OpenBao
#       role names, each with its JSON object;
#   B2  the binder's identity fx-openbao-db-binder: a ServiceAccount with no
#       token mount, a Role of exactly get and list on pods and get and
#       create on pods/exec, bound to it;
#   B3  Job openbao-db-bind-<hash>: runs as that ServiceAccount with no token
#       mount, the image alpine/k8s 1.31.4 of the Harbor proxy, exactly the
#       environment below (no name holds PASSWORD, TOKEN, KEY or SECRET:
#       policy secret-not-in-env), a projected token of audience openbao, an
#       API token and the cluster CA, the roles ConfigMap and its script;
#   B4  the Job's name moves when an entry changes and stays when nothing
#       does; with no entry nothing renders;
#   B5  on a cluster with Cilium the rule that lets the OpenBao server pods
#       reach this Cluster's instances on 5432 renders beside the Job, with
#       exactly the text below (a default deny is never started by it);
#       without the API, or with no entry, it does not render;
#   B6  the Job never gives up (restartPolicy OnFailure, the largest
#       backoffLimit): nothing else would run it again;
#   F1-F14 each refused input fails the render with its message.
#
# Then the Job's script runs (sh, as the image runs it) with stand-ins for
# kubectl (the primary instance and psql inside it) and curl (OpenBao):
#
#   S1  a run: exit 0; in this order: the probe of the primary, the login, the
#       rights on the connection and the two roles, the setup step (one psql
#       session), the connection, the static role, the dynamic role and the
#       revocation of its token; the setup step is exactly the text below
#       (the management role made outside managed.roles with LOGIN CREATEROLE
#       NOSUPERUSER NOINHERIT, pg_signal_backend, the ADMIN OPTION with
#       INHERIT FALSE and SET FALSE on both group roles and on the static
#       role, the static role's setRole, the group roles' rights in database
#       wordpress); the connection, the static role and the dynamic role are
#       exactly the payloads below; the connection's password is the 40
#       characters of the setup step and is nowhere else: not in the log, an
#       argument, a call or a file left in the work directory;
#   S2  a right OpenBao does not grant: exit 1 for the Job to retry, the
#       path named, no setup step and no write;
#   S3  a static role the operator has not made yet: exit 1 for the Job to
#       retry, the role named, no login, no setup step;
#   S4  a server older than PostgreSQL 16: exit 1 at once;
#   S5  a failed setup step: exit 1 with psql's error line, never the
#       statement or the password, and nothing written to OpenBao;
#   S6  a refused connection: exit 1, the path named, no role written.
#
# Every expected value is written here, not read from the render under test.
# Tools: helm, yq (v4.44.3: plain selections, one document at a time), jq,
# sh, diff.
set -euo pipefail

LIB="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }

FX="$TMP/fx"
mkdir -p "$FX/templates"
printf 'apiVersion: v2\nname: fx\nversion: 0.1.0\ndependencies:\n  - name: secrets-lib\n    version: 0.1.0\n    repository: "file://%s"\n' "$LIB" > "$FX/Chart.yaml"
printf '%s\n' '{{- include "openova.dbBinder" (dict "ctx" . "cluster" .Values.cluster "static" .Values.static "dynamic" .Values.dynamic) }}' > "$FX/templates/all.yaml"
cat > "$FX/values.yaml" <<'EOF'
cluster: wordpress-db
static:
  - {serviceAccount: wordpress, database: wordpress, role: wordpress_app, setRole: wordpress}
dynamic:
  - {serviceAccount: reports, database: wordpress, mode: ro, ttl: 2m}
EOF
helm dependency build "$FX" >/dev/null
render() { helm template fx "$FX" --namespace acme "$@"; }
render > "$TMP/r.yaml"
one() { yq e "$2" "$1" | grep -v -x -e '---' -e '' || true; }  # one answer per document

# B1
roles="$(one "$TMP/r.yaml" 'select(.kind == "ConfigMap" and .metadata.name == "wordpress-db-openbao-db-roles") | .data | to_entries | .[] | .key + " " + .value')"
want_roles='acme.reports.wordpress.ro {"database":"wordpress","mode":"ro","serviceAccount":"reports","ttl":"2m"}
acme.wordpress.wordpress {"database":"wordpress","role":"wordpress_app","serviceAccount":"wordpress","setRole":"wordpress"}'
if [ "$roles" = "$want_roles" ]; then pass "B1 the roles ConfigMap holds the two OpenBao roles, each with its JSON object"
else fail "B1 roles ConfigMap: $roles"; fi

# B2
sa="$(one "$TMP/r.yaml" 'select(.kind == "ServiceAccount") | .metadata.name + " " + .metadata.namespace + " " + (.automountServiceAccountToken | tostring)')"
rules="$(one "$TMP/r.yaml" 'select(.kind == "Role") | .metadata.name + " " + ([.rules[] | (.resources | join(",")) + ":" + (.verbs | join(","))] | join(" "))')"
bind="$(one "$TMP/r.yaml" 'select(.kind == "RoleBinding") | .metadata.name + " " + .roleRef.name + " " + .subjects[0].name + " " + .subjects[0].namespace')"
if [ "$sa" = "fx-openbao-db-binder acme false" ] && [ "$rules" = "fx-openbao-db-binder pods:get,list pods/exec:get,create pushsecrets:get configmaps:create configmaps:get,patch secretproviderclasses:get,list" ] \
  && [ "$bind" = "fx-openbao-db-binder fx-openbao-db-binder fx-openbao-db-binder acme" ]; then
  pass "B2 identity fx-openbao-db-binder: no token mount; get and list pods, get and create pods/exec, what the rotator reads and its status; bound"
else fail "B2 identity: '$sa' rules '$rules' binding '$bind'"; fi

# B3
JOBSEL='select(.kind == "Job") | .spec.template.spec'
job="$(one "$TMP/r.yaml" 'select(.kind == "Job") | .metadata.name')"
env="$(one "$TMP/r.yaml" "$JOBSEL"' | .containers[0].env[] | .name + "=" + .value')"
want_env='BAO_ADDR=https://openbao.openbao.svc.cluster.local:8202
BAO_CACERT=/etc/openbao-listener/ca.crt
BAO_K8S_AUTH_PATH=kubernetes
BAO_ROLE=db-binder
JWT_FILE=/var/run/secrets/openova-db-bind/jwt
KUBE_API=https://kubernetes.default.svc
KUBE_DIR=/var/run/secrets/openova-db-bind-kube
DB_NAMESPACE=acme
DB_CLUSTER=wordpress-db
ROLES_DIR=/etc/openbao-db-bind/roles
STATUS_NAME=wordpress-db-openbao-db-rotation
WORK_DIR=/work
HOME=/work
KUBECACHEDIR=/cache'
spec="$(one "$TMP/r.yaml" "$JOBSEL"' | .serviceAccountName + " " + (.automountServiceAccountToken | tostring) + " " + .containers[0].image')"
vols="$(one "$TMP/r.yaml" "$JOBSEL"' | [.volumes[] | .name + ":" + (.emptyDir.medium // .emptyDir.sizeLimit // .configMap.name // .secret.secretName // ([.projected.sources[] | (.serviceAccountToken.audience // "api") + "/" + (.serviceAccountToken.path // .configMap.name)] | join(",")))] | join(" ")')"
scm="$(one "$TMP/r.yaml" 'select(.kind == "ConfigMap" and .metadata.name == "'"$job"'") | .data | keys | join(",")')"
bad_env="$(printf '%s\n' "$env" | cut -d= -f1 | grep -E 'PASSWORD|TOKEN|KEY|SECRET' || true)"
if grep -q -x -E 'openbao-db-bind-[0-9a-f]{10}' <<<"$job" && [ "$env" = "$want_env" ] && [ -z "$bad_env" ] \
  && [ "$spec" = "fx-openbao-db-binder false harbor.openova.io/proxy-dockerhub/alpine/k8s:1.31.4" ] \
  && [ "$vols" = "script:$job roles:wordpress-db-openbao-db-roles jwt:openbao/jwt kube:api/token,api/kube-root-ca.crt work:Memory cache:64Mi openbao-ca:wordpress-db-openbao-db-ca" ] \
  && [ "$scm" = "bind.sh" ]; then
  pass "B3 Job $job: its identity, image, environment, tokens, roles and script"
else fail "B3 Job '$job': spec '$spec' volumes '$vols' script keys '$scm' env names refused '$bad_env' env: $(printf '%s ' $env)"; fi

# B4
render --set-json 'dynamic=[{"serviceAccount":"reports","database":"wordpress","mode":"ro","ttl":"3m"}]' > "$TMP/r2.yaml"
render > "$TMP/r3.yaml"
render --set 'static=null' --set 'dynamic=null' > "$TMP/r4.yaml"
j2="$(one "$TMP/r2.yaml" 'select(.kind == "Job") | .metadata.name')"
j3="$(one "$TMP/r3.yaml" 'select(.kind == "Job") | .metadata.name')"
if [ -n "$j2" ] && [ "$j2" != "$job" ] && [ "$j3" = "$job" ] && [ "$(grep -c '^kind:' "$TMP/r4.yaml" || true)" = 0 ]; then
  pass "B4 a changed entry renames the Job ($job -> $j2), an unchanged render keeps it, no entry renders nothing"
else fail "B4 Job names '$job' '$j2' '$j3'; objects with no entry: $(grep -c '^kind:' "$TMP/r4.yaml" || true)"; fi

# B5
CILIUM=(--api-versions cilium.io/v2)
render "${CILIUM[@]}" > "$TMP/r5.yaml"
render "${CILIUM[@]}" --set 'static=null' --set 'dynamic=null' > "$TMP/r6.yaml"
render "${CILIUM[@]}" --set openova.secrets.openbaoNamespace=store > "$TMP/r7.yaml"
RULESEL='select(.kind == "CiliumNetworkPolicy")'
rule="$(one "$TMP/r5.yaml" "$RULESEL"' | .metadata.namespace + "/" + .metadata.name + " " + (.spec | del(.description) | tojson)' | tr -d ' \n')"
want_rule='acme/wordpress-db-openbao-db-engine{"endpointSelector":{"matchLabels":{"cnpg.io/cluster":"wordpress-db"}},"enableDefaultDeny":{"ingress":false},"ingress":[{"fromEndpoints":[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"openbao","app.kubernetes.io/name":"openbao","component":"server"}}],"toPorts":[{"ports":[{"port":"5432","protocol":"TCP"}]}]}]}'
rule_ns="$(one "$TMP/r7.yaml" "$RULESEL"' | .spec.ingress[0].fromEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"]')"
if [ "$rule" = "$want_rule" ] && [ "$rule_ns" = store ] && ! grep -q 'kind: CiliumNetworkPolicy' "$TMP/r.yaml" \
  && ! grep -q '^kind:' "$TMP/r6.yaml"; then
  pass "B5 the rule for the OpenBao server pods on 5432 renders beside the Job, for this Cluster's instances only"
else fail "B5 rule: '$rule' namespace setting: '$rule_ns' without the API: $(grep -c 'kind: CiliumNetworkPolicy' "$TMP/r.yaml" || true) with no entry: $(grep -c '^kind:' "$TMP/r6.yaml" || true)"; fi

# B6
retry="$(one "$TMP/r.yaml" 'select(.kind == "Job") | .spec.template.spec.restartPolicy + " " + (.spec.backoffLimit | tostring)')"
if [ "$retry" = "OnFailure 2147483647" ]; then pass "B6 the Job runs again until it succeeds ($retry)"
else fail "B6 the Job gives up: '$retry'"; fi

# F1-F14
refuse() {  # $1 label $2 message, rest: helm flags
  local l="$1" m="$2"; shift 2
  if render "$@" > "$TMP/f.out" 2>&1; then fail "$l rendered"; elif grep -q -F -- "$m" "$TMP/f.out"; then pass "$l refused: $m"
  else fail "$l refused without '$m': $(tail -n 1 "$TMP/f.out")"; fi
}
# The entries of values.yaml, each case changing one field (a list is replaced whole).
S0='"serviceAccount":"wordpress","database":"wordpress","role":"wordpress_app"'
D0='"serviceAccount":"reports","database":"wordpress","mode":"ro"'
refuse F1 'cluster "Bad_name" is not a CloudNativePG Cluster name' --set cluster=Bad_name
refuse F2 'dynamic serviceAccount "a.b" is not a service account name' --set-json 'dynamic=[{"serviceAccount":"a.b","database":"wordpress","mode":"ro"}]'
refuse F3 'dynamic database "WordPress" is not' --set-json 'dynamic=[{"serviceAccount":"reports","database":"WordPress","mode":"ro"}]'
refuse F4 'dynamic mode "admin" of reports/wordpress is neither ro nor rw' --set-json 'dynamic=[{"serviceAccount":"reports","database":"wordpress","mode":"admin"}]'
refuse F5 'ttl "25h" of reports/wordpress/ro is longer than 24h' --set-json "dynamic=[{$D0,\"ttl\":\"25h\"}]"
refuse F6 'ttl "1d" of reports/wordpress/ro is not' --set-json "dynamic=[{$D0,\"ttl\":\"1d\"}]"
refuse F7 '"postgres" is not a role a static entry may name' --set-json 'static=[{"serviceAccount":"wordpress","database":"wordpress","role":"postgres"}]'
refuse F8 '"pg_monitor" is not a role a static entry may name' --set-json "static=[{$S0,\"setRole\":\"pg_monitor\"}]"
refuse F9 'static role "wordpress_ro" is a group role of the dynamic entries' --set-json 'static=[{"serviceAccount":"wordpress","database":"wordpress","role":"wordpress_ro"}]'
refuse F10 'database role "wordpress_app" is named by two static entries' --set-json "static=[{$S0},{\"serviceAccount\":\"other\",\"database\":\"wordpress\",\"role\":\"wordpress_app\"}]"
refuse F11 'the OpenBao role acme.reports.wordpress.ro is listed twice' --set-json "dynamic=[{$D0},{$D0,\"ttl\":\"5m\"}]"
refuse F12 'the static entry of wordpress/wordpress names no role' --set-json 'static=[{"serviceAccount":"wordpress","database":"wordpress"}]'
refuse F13 'static and dynamic must be lists' --set-json 'static={"a":"b"}'
refuse F14 'static serviceAccount "Wordpress" is not a service account name' --set-json 'static=[{"serviceAccount":"Wordpress","database":"wordpress","role":"wordpress_app"}]'

# ── The script, with stand-ins ──────────────────────────────────────────────
one "$TMP/r.yaml" 'select(.kind == "ConfigMap" and .metadata.name == "'"$job"'") | .data["bind.sh"]' > "$TMP/bind.sh"
mkdir -p "$TMP/roles" "$TMP/bin"
one "$TMP/r.yaml" 'select(.kind == "ConfigMap" and .metadata.name == "wordpress-db-openbao-db-roles") | .data | to_entries | .[] | .key' \
  | while read -r k; do one "$TMP/r.yaml" 'select(.kind == "ConfigMap" and .metadata.name == "wordpress-db-openbao-db-roles") | .data["'"$k"'"]' > "$TMP/roles/$k"; done
cat > "$TMP/bin/kubectl" <<'EOF'
#!/usr/bin/env bash
# kubectl stand-in: the primary instance and psql inside it.
printf 'kubectl %s\n' "$*" >> "$FAKE/calls"
case "$*" in
  "-n acme get pods -l cnpg.io/cluster=wordpress-db,cnpg.io/instanceRole=primary --field-selector=status.phase=Running -o jsonpath={.items[*].metadata.name}")
    printf 'wordpress-db-1' ;;
  "-n acme exec -i wordpress-db-1 -c postgres -- psql -X -q -v ON_ERROR_STOP=1 -U postgres -d postgres"*)
    in="$(cat)"
    case "$in" in
      *pg_is_in_recovery*) printf '%s\n' "${FAKE_PROBE:-primary||}" ;;
      *)
        printf '%s\n' "$in" > "$FAKE/setup.sql"
        if [ -n "${FAKE_SETUP_FAIL:-}" ]; then
          printf 'psql:<stdin>:5: ERROR:  syntax error at or near "WITH"\nLINE 1: %s\n' "$(printf '%s\n' "$in" | sed -n 5p)" >&2
          exit 3
        fi ;;
    esac ;;
  "-n acme get configmap wordpress-db-openbao-db-rotation --ignore-not-found -o json") ;;
  *) echo "kubectl stand-in: unexpected $*" >&2; exit 9 ;;
esac
EOF
cat > "$TMP/bin/curl" <<'EOF'
#!/usr/bin/env bash
# curl stand-in: OpenBao. Logs the arguments, the method and path of every
# call, and keeps the body of each path.
printf 'curl %s\n' "$*" >> "$FAKE/args"
m=GET; url=""; data=""; w=""; hdr=""; ca=""
while [ $# -gt 0 ]; do
  case "$1" in
    -X) m="$2"; shift 2 ;;
    -H) hdr="$2"; shift 2 ;;
    --data-binary) data="$2"; shift 2 ;;
    -w) w="$2"; shift 2 ;;
    --cacert) ca="$2"; shift 2 ;;
    --max-time|--retry) shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
[ -n "$ca" ] && [ "$ca" = "${BAO_CACERT:-}" ] || url="no-cacert"
path="${url#http://bao.test:8200/v1/}"
body=""
case "$data" in @-|@/dev/stdin) body="$(cat)" ;; @*) body="$(cat "${data#@}")" ;; esac
printf 'bao %s %s\n' "$m" "$path" >> "$FAKE/calls"
[ "$m" = GET ] || printf '%s\n' "$body" > "$FAKE/body.$(printf '%s' "$path" | tr '/' '_')"
code=200; out='{}'
if [ "$path" != auth/kubernetes/login ] && ! grep -q -x -F 'X-Vault-Token: t-fake' "${hdr#@}" 2>/dev/null; then code=403; out='{"errors":["permission denied"]}'
else
  case "$path" in
    auth/kubernetes/login) out='{"auth":{"client_token":"t-fake"}}' ;;
    sys/capabilities-self)
      p="$(printf '%s' "$body" | jq -r '.paths[0]')"
      if [ "$p" = "${FAKE_DENY:-}" ]; then out="{\"$p\":[\"deny\"]}"; else out="{\"$p\":[\"create\",\"read\",\"update\"]}"; fi ;;
    db/static-roles/*) if [ "$m" = GET ]; then code=404; out='{"errors":[]}'; else code=204; out=''; fi ;;
    db/config/*) code="${FAKE_CONFIG_CODE:-204}"; out='' ;;
    db/*|auth/token/revoke-self) code=204; out='' ;;
  esac
fi
printf '%s' "$out"
[ -z "$w" ] || printf '\n%s' "$code"
EOF
chmod +x "$TMP/bin/kubectl" "$TMP/bin/curl"
run() {  # $1 case directory, rest: VAR=value of the case; the exit code, the log in <dir>/log
  local d="$TMP/$1"; shift
  rm -rf "$d"; mkdir -p "$d/work" "$d/kube"
  printf 'jwt-of-the-binder' > "$d/jwt"; printf 'api-of-the-binder' > "$d/kube/token"; printf 'ca' > "$d/kube/ca.crt"
  local rc=0
  env -i PATH="$TMP/bin:$PATH" FAKE="$d" BAO_ADDR=http://bao.test:8200 BAO_CACERT=/etc/openbao-listener/ca.crt BAO_K8S_AUTH_PATH=kubernetes BAO_ROLE=db-binder \
    JWT_FILE="$d/jwt" KUBE_API=https://kubernetes.default.svc KUBE_DIR="$d/kube" DB_NAMESPACE=acme DB_CLUSTER=wordpress-db \
    ROLES_DIR="$TMP/roles" STATUS_NAME=wordpress-db-openbao-db-rotation WORK_DIR="$d/work" HOME="$d/work" "$@" sh "$TMP/bind.sh" > "$d/log" 2>&1 || rc=$?
  echo "$rc"
}

# S1
rc="$(run s1)"
D="$TMP/s1"
pw="$(sed -n "s/^ALTER ROLE openbao_dbadmin WITH LOGIN NOSUPERUSER NOCREATEDB CREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD '\([A-Za-z0-9]*\)';\$/\1/p" "$D/setup.sql" 2>/dev/null || true)"
cat > "$TMP/calls.want" <<'EOF'
kubectl -n acme get pods -l cnpg.io/cluster=wordpress-db,cnpg.io/instanceRole=primary --field-selector=status.phase=Running -o jsonpath={.items[*].metadata.name}
kubectl -n acme exec -i wordpress-db-1 -c postgres -- psql -X -q -v ON_ERROR_STOP=1 -U postgres -d postgres -t -A
bao POST auth/kubernetes/login
bao POST sys/capabilities-self
bao POST sys/capabilities-self
bao POST sys/capabilities-self
kubectl -n acme exec -i wordpress-db-1 -c postgres -- psql -X -q -v ON_ERROR_STOP=1 -U postgres -d postgres
bao POST db/config/acme.wordpress-db
bao GET db/static-roles/acme.wordpress.wordpress
kubectl -n acme get configmap wordpress-db-openbao-db-rotation --ignore-not-found -o json
bao POST db/static-roles/acme.wordpress.wordpress
bao POST db/roles/acme.reports.wordpress.ro
bao POST auth/token/revoke-self
EOF
cat > "$TMP/setup.want" <<'EOF'
SET log_statement = 'none';
SET log_min_duration_statement = -1;
SET log_min_error_statement = panic;
DO $do$ BEGIN IF NOT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = 'openbao_dbadmin') THEN CREATE ROLE openbao_dbadmin; END IF; END $do$;
ALTER ROLE openbao_dbadmin WITH LOGIN NOSUPERUSER NOCREATEDB CREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD '<password>';
GRANT pg_signal_backend TO openbao_dbadmin WITH INHERIT TRUE, SET FALSE;
DO $do$ BEGIN IF NOT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = 'wordpress_ro') THEN CREATE ROLE "wordpress_ro" NOLOGIN; END IF; END $do$;
GRANT "wordpress_ro" TO openbao_dbadmin WITH ADMIN OPTION, INHERIT FALSE, SET FALSE;
DO $do$ BEGIN IF NOT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = 'wordpress_rw') THEN CREATE ROLE "wordpress_rw" NOLOGIN; END IF; END $do$;
GRANT "wordpress_rw" TO openbao_dbadmin WITH ADMIN OPTION, INHERIT FALSE, SET FALSE;
GRANT "wordpress_app" TO openbao_dbadmin WITH ADMIN OPTION, INHERIT FALSE, SET FALSE;
ALTER ROLE "wordpress_app" SET role TO 'wordpress';
DO $do$ BEGIN IF EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = 'wordpress_app_b') THEN ALTER ROLE "wordpress_app_b" SET role TO 'wordpress'; END IF; END $do$;
DO $do$ BEGIN IF EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = 'wordpress_app_c') THEN ALTER ROLE "wordpress_app_c" SET role TO 'wordpress'; END IF; END $do$;
\connect wordpress
SELECT pg_catalog.pg_get_userbyid(datdba) AS owner FROM pg_catalog.pg_database WHERE datname = current_database() \gset
GRANT USAGE ON SCHEMA public TO "wordpress_ro";
GRANT USAGE, CREATE ON SCHEMA public TO "wordpress_rw";
GRANT SELECT ON ALL TABLES IN SCHEMA public TO "wordpress_ro";
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO "wordpress_rw";
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO "wordpress_rw";
ALTER DEFAULT PRIVILEGES FOR ROLE :"owner" IN SCHEMA public GRANT SELECT ON TABLES TO "wordpress_ro";
ALTER DEFAULT PRIVILEGES FOR ROLE :"owner" IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO "wordpress_rw";
ALTER DEFAULT PRIVILEGES FOR ROLE :"owner" IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO "wordpress_rw";
ALTER DEFAULT PRIVILEGES FOR ROLE "wordpress_rw" IN SCHEMA public GRANT SELECT ON TABLES TO "wordpress_ro";
ALTER DEFAULT PRIVILEGES FOR ROLE "wordpress_rw" IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO "wordpress_rw";
ALTER DEFAULT PRIVILEGES FOR ROLE "wordpress_rw" IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO "wordpress_rw";
EOF
cfg="$(jq -c -S . "$D/body.db_config_acme.wordpress-db" 2>/dev/null || true)"
want_cfg='{"allowed_roles":["acme.wordpress.wordpress","acme.reports.wordpress.ro"],"connection_url":"postgresql://{{username}}:{{password}}@wordpress-db-rw.acme.svc:5432/postgres?sslmode=require","max_connection_lifetime":"5s","password":"<password>","password_authentication":"scram-sha-256","plugin_name":"postgresql-database-plugin","username":"openbao_dbadmin","verify_connection":true}'
st="$(jq -c -S . "$D/body.db_static-roles_acme.wordpress.wordpress" 2>/dev/null || true)"
dy="$(jq -c -S . "$D/body.db_roles_acme.reports.wordpress.ro" 2>/dev/null || true)"
want_dy='{"creation_statements":["CREATE ROLE \"{{name}}\" WITH LOGIN PASSWORD '"'"'{{password}}'"'"' VALID UNTIL '"'"'{{expiration}}'"'"' IN ROLE \"wordpress_ro\";","ALTER ROLE \"{{name}}\" SET role TO '"'"'wordpress_ro'"'"';"],"db_name":"acme.wordpress-db","default_ttl":"2m","max_ttl":"24h","revocation_statements":["SELECT pg_catalog.pg_terminate_backend(pid) FROM pg_catalog.pg_stat_activity WHERE usename = '"'"'{{name}}'"'"';","DROP ROLE IF EXISTS \"{{name}}\";"]}'
leak=""
if [ -n "$pw" ]; then
  grep -l -r -F "$pw" "$D/log" "$D/calls" "$D/args" "$D/work" >/dev/null 2>&1 && leak="$(grep -l -r -F "$pw" "$D/log" "$D/calls" "$D/args" "$D/work" | tr '\n' ' ')"
fi
if [ "$rc" = 0 ] && diff -u "$TMP/calls.want" "$D/calls" > "$TMP/calls.diff" \
  && [ "${#pw}" = 40 ] && sed "s/$pw/<password>/" "$D/setup.sql" | diff -u "$TMP/setup.want" - > "$TMP/setup.diff" \
  && [ "$(printf '%s' "$cfg" | sed "s/$pw/<password>/")" = "$want_cfg" ] \
  && [ "$st" = '{"db_name":"acme.wordpress-db","rotation_period":"87600h","username":"wordpress_app"}' ] \
  && [ "$dy" = "$want_dy" ] && [ -z "$leak" ] && ! grep -q -i -E 'REASSIGN|DROP OWNED' "$D/body.db_roles_acme.reports.wordpress.ro"; then
  pass "S1 probe, login, rights, setup step, connection, static role, dynamic role, revocation; the password of 40 is only in the setup step and the connection"
else
  fail "S1 exit $rc, password of ${#pw}, leaks in '$leak'; $(cat "$TMP/calls.diff" "$TMP/setup.diff" 2>/dev/null | sed -n '1,30p' | tr '\n' '|') cfg $cfg static $st dynamic $dy log: $(tail -n 3 "$D/log" | tr '\n' '|')"
fi

# S2
rc="$(run s2 FAKE_DENY=db/roles/acme.reports.wordpress.ro)"
D="$TMP/s2"
if [ "$rc" = 1 ] && grep -q -F 'FATAL: no create and update right on: db/roles/acme.reports.wordpress.ro; the Job tries again' "$D/log" \
  && [ "$(grep -c 'exec' "$D/calls")" = 1 ] && ! grep -q '^bao POST db/' "$D/calls" && [ ! -e "$D/setup.sql" ]; then
  pass "S2 a right not granted: exit 1, the path named, no setup step, no write"
else fail "S2 exit $rc; calls: $(tr '\n' '|' < "$D/calls"); log: $(tail -n 2 "$D/log" | tr '\n' '|')"; fi

# S3
rc="$(run s3 'FAKE_PROBE=primary|wordpress_app|')"
D="$TMP/s3"
if [ "$rc" = 1 ] && grep -q -F 'FATAL: in wordpress-db-1: missing roles|databases: wordpress_app|; the Job tries again' "$D/log" \
  && ! grep -q '^bao ' "$D/calls" && [ ! -e "$D/setup.sql" ]; then
  pass "S3 a static role not made yet: exit 1, the role named, no login, no setup step"
else fail "S3 exit $rc; calls: $(tr '\n' '|' < "$D/calls"); log: $(tail -n 2 "$D/log" | tr '\n' '|')"; fi

# S4
rc="$(run s4 'FAKE_PROBE=old||')"
D="$TMP/s4"
if [ "$rc" = 1 ] && grep -q -F 'older than PostgreSQL 16' "$D/log" && ! grep -q '^bao ' "$D/calls"; then
  pass "S4 a server older than PostgreSQL 16: exit 1 at once"
else fail "S4 exit $rc; log: $(tail -n 2 "$D/log" | tr '\n' '|')"; fi

# S5
rc="$(run s5 FAKE_SETUP_FAIL=1)"
D="$TMP/s5"
pw5="$(sed -n "s/.* PASSWORD '\([A-Za-z0-9]*\)';\$/\1/p" "$D/setup.sql" 2>/dev/null || true)"
if [ "$rc" = 1 ] && [ "${#pw5}" = 40 ] && grep -q -F 'FATAL: the setup step in wordpress-db-1 failed: psql:<stdin>:5: ERROR:  syntax error at or near "WITH"' "$D/log" \
  && ! grep -q -F "$pw5" "$D/log" && ! grep -q 'LINE 1' "$D/log" && ! grep -q '^bao POST db/' "$D/calls" && [ -z "$(ls -A "$D/work" | grep -v -x -e kubeconfig -e static -e dynamic || true)" ]; then
  pass "S5 a failed setup step: exit 1 with psql's error line, not the statement or the password; nothing written, no file left"
else fail "S5 exit $rc; log: $(tail -n 3 "$D/log" | tr '\n' '|'); work: $(ls -A "$D/work" | tr '\n' ' ')"; fi

# S6
rc="$(run s6 FAKE_CONFIG_CODE=400)"
D="$TMP/s6"
if [ "$rc" = 1 ] && grep -q -F 'FATAL: writing db/config/acme.wordpress-db failed (HTTP 400)' "$D/log" && ! grep -q '^bao POST db/.*roles' "$D/calls" \
  && [ "$(tail -n 1 "$D/calls")" = "bao POST auth/token/revoke-self" ]; then
  pass "S6 a refused connection: exit 1, the path named, no role written, the token revoked"
else fail "S6 exit $rc; calls: $(tr '\n' '|' < "$D/calls"); log: $(tail -n 2 "$D/log" | tr '\n' '|')"; fi

if [ "$FAIL" -ne 0 ]; then echo "FAIL: secrets-lib database binder"; exit 1; fi
echo "PASS: secrets-lib database binder (yq $(yq --version | awk '{print $NF}'))"
